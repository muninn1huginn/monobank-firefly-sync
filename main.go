package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/mono"
	"github.com/muninn1huginn/monobank-firefly-sync/cnf"
	"github.com/muninn1huginn/monobank-firefly-sync/dest/fireflyiii"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

const (
	shutdownTimeout = 10 * time.Second
	pollerStateFile = "statement-poller.json"
)

func main() {
	log.Logger = zerolog.New(os.Stdout).With().Timestamp().Logger()
	if err := run(); err != nil {
		log.Error().Err(err).Msg("Exiting with error")
		os.Exit(1)
	}
	log.Info().Msg("Shutdown successful. Bye!!!")
}

func run() error {
	cfg, err := cnf.Parse()
	if err != nil {
		return err
	}
	if err := loggingInit(cfg.LogLevel); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT)
	defer stop()

	ffi, err := fireflyiii.New(cfg.FFIURL, cfg.FFIToken, fireflyiii.Options{})
	if err != nil {
		return err
	}
	pingCtx, cancelPing := context.WithTimeout(ctx, 15*time.Second)
	if err := ffi.Ping(pingCtx); err != nil {
		// Not fatal: events are spooled and retried until Firefly III is reachable
		log.Error().Err(err).Msg("Firefly III is not reachable or the token is invalid")
	} else {
		log.Info().Msg("Firefly III connection verified")
	}
	cancelPing()

	spool, err := queue.Open(cfg.SpoolDir, queue.Options{MaxAttempts: cfg.SpoolMaxAttempts, MaxEvents: cfg.SpoolMaxEvents})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Handler:           newMux(cfg.WebhookSecret, spool),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	log.Info().Str("addr", ln.Addr().String()).Msg("Listening")

	var wg sync.WaitGroup
	workerCtx, stopWorker := context.WithCancel(context.Background())
	defer stopWorker()
	wg.Add(1)
	go func() {
		defer wg.Done()
		spool.Run(workerCtx, ffi)
	}()

	serveErr := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	registered := make(chan struct{})
	if cfg.RegisterWebhook {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(registered)
			log.Warn().Str("host", cfg.FBSHost).Msg("Registering monobank webhook (replaces the current one)")
			if err := mono.NewRegistrar(cfg.MonobankAPIToken).Register(ctx, cfg.WebhookURL()); err != nil {
				log.Error().Err(err).Msg("Monobank webhook registration failed; events will not arrive until it is registered")
				return
			}
			log.Info().Msg("Monobank webhook registered")
		}()
	} else {
		close(registered)
		log.Info().Msg("Webhook registration disabled (MONO_REGISTER_WEBHOOK=false)")
	}

	if cfg.PollingEnabled() {
		poller, err := mono.NewPoller(ffi, mono.NewStatementClient(cfg.MonobankAPIToken), spool, mono.PollerOptions{
			Interval:  cfg.PollInterval,
			Backfill:  time.Duration(cfg.BackfillDays) * 24 * time.Hour,
			Lookback:  cfg.PollLookback,
			StateFile: filepath.Join(cfg.SpoolDir, pollerStateFile),
		})
		if err != nil {
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Registration and statements share the Monobank rate limit
			select {
			case <-ctx.Done():
				return
			case <-registered:
			}
			poller.Run(ctx)
		}()
	} else {
		log.Info().Msg("Statement polling disabled (needs MONOBANK_API_TOKEN and MONO_POLL_INTERVAL > 0)")
	}

	var runErr error
	select {
	case <-ctx.Done():
		log.Info().Msg("Signal received. Shutting down...")
	case err := <-serveErr:
		runErr = err
		log.Error().Err(err).Msg("HTTP server failed")
	}
	stop()

	// Stop accepting webhooks first, then stop the worker. An interrupted
	// delivery stays in the spool and is retried on the next start.
	shCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shCtx); err != nil {
		log.Error().Err(err).Msg("HTTP server shutdown failed")
		runErr = errors.Join(runErr, err)
	}
	stopWorker()
	wg.Wait()
	log.Info().Int("pending", spool.Pending()).Int("failed", spool.Failed()).Msg("Spool state at shutdown")
	return runErr
}

// newMux routes the secret webhook endpoint and an unauthenticated health check
func newMux(webhookSecret string, q mono.Enqueuer) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle(mono.WebhookPathPrefix, mono.NewWebhookHandler(webhookSecret, q))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// loggingInit setups the logging of whole app
func loggingInit(logLevel string) error {
	level, err := zerolog.ParseLevel(logLevel)
	if err != nil || level == zerolog.NoLevel {
		return errors.New(`LOG_LEVEL is unrecognized. Eligible log levels are: trace, debug, info, warn, error, fatal, panic`)
	}
	zerolog.SetGlobalLevel(level)
	log.Debug().Msg("Logger initialized")
	return nil
}
