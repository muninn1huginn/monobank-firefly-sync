// Package queue implements a small durable on-disk spool for bank events.
//
// An event is acknowledged to the bank only after it has been fsync'ed to
// <dir>/pending. A single worker delivers pending events in order of their
// next attempt time, with bounded exponential backoff. Events that fail
// permanently or exhaust their attempts are moved to <dir>/failed for manual
// inspection; they are never silently dropped. Moving files from failed back
// to pending and restarting the service requeues them.
package queue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

const (
	pendingDir = "pending"
	failedDir  = "failed"
	fileExt    = ".json"
)

var (
	// ErrFull is returned when the spool holds too many events
	ErrFull = errors.New("spool is full")
)

// Processor delivers an event to its destination. Implementations must be
// idempotent: the same event can be delivered more than once.
type Processor interface {
	Process(ctx context.Context, trans *dto.TransactionDTO) error
}

// Options control retry and capacity behaviour
type Options struct {
	// MaxAttempts before an event is moved to failed
	MaxAttempts int
	// BaseBackoff is the delay after the first failed attempt; doubles after each attempt
	BaseBackoff time.Duration
	// MaxBackoff caps the delay between attempts
	MaxBackoff time.Duration
	// MaxEvents caps pending+failed events on disk
	MaxEvents int
}

func (o *Options) setDefaults() {
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 12
	}
	if o.BaseBackoff <= 0 {
		o.BaseBackoff = 5 * time.Second
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 15 * time.Minute
	}
	if o.MaxEvents <= 0 {
		o.MaxEvents = 10000
	}
}

// record is the on-disk representation of a spooled event
type record struct {
	Event       dto.TransactionDTO `json:"event"`
	ReceivedAt  time.Time          `json:"received_at"`
	Attempts    int                `json:"attempts"`
	NextAttempt time.Time          `json:"next_attempt"`
	LastError   string             `json:"last_error,omitempty"`
}

// Spool is a durable FIFO-ish queue with retries
type Spool struct {
	dir  string
	opts Options
	now  func() time.Time

	mu     sync.Mutex
	items  map[string]*record // key -> record, pending only
	failed int
	wake   chan struct{}
}

// Open creates the spool directories and loads pending events left from a previous run
func Open(dir string, opts Options) (*Spool, error) {
	opts.setDefaults()
	s := &Spool{
		dir:   dir,
		opts:  opts,
		now:   time.Now,
		items: map[string]*record{},
		wake:  make(chan struct{}, 1),
	}
	for _, d := range []string{pendingDir, failedDir} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, fmt.Errorf("create spool dir: %w", err)
		}
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Spool) load() error {
	entries, err := os.ReadDir(filepath.Join(s.dir, pendingDir))
	if err != nil {
		return fmt.Errorf("read spool: %w", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, fileExt) {
			continue // leftovers of interrupted atomic writes end with .tmp
		}
		path := filepath.Join(s.dir, pendingDir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read spooled event %s: %w", name, err)
		}
		rec := &record{}
		if err := json.Unmarshal(b, rec); err != nil {
			log.Error().Err(err).Str("file", name).Msg("Corrupted spooled event, moving to failed")
			_ = os.Rename(path, filepath.Join(s.dir, failedDir, name))
			continue
		}
		s.items[strings.TrimSuffix(name, fileExt)] = rec
	}
	failed, err := os.ReadDir(filepath.Join(s.dir, failedDir))
	if err != nil {
		return fmt.Errorf("read failed spool: %w", err)
	}
	s.failed = len(failed)
	if len(s.items) > 0 || s.failed > 0 {
		log.Info().Int("pending", len(s.items)).Int("failed", s.failed).Msg("Spool loaded")
	}
	return nil
}

// Key returns the spool key of an event, derived from its external id
func Key(trans *dto.TransactionDTO) string {
	sum := sha256.Sum256([]byte(trans.ExternalID()))
	return hex.EncodeToString(sum[:])
}

// Enqueue durably stores an event. Enqueueing an event that is already
// pending is a no-op, which absorbs bank redeliveries.
func (s *Spool) Enqueue(trans *dto.TransactionDTO) (duplicate bool, err error) {
	key := Key(trans)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[key]; ok {
		return true, nil
	}
	if len(s.items)+s.failed >= s.opts.MaxEvents {
		return false, ErrFull
	}
	now := s.now()
	rec := &record{Event: *trans, ReceivedAt: now, NextAttempt: now}
	if err := s.write(pendingDir, key, rec); err != nil {
		return false, err
	}
	s.items[key] = rec
	s.signal()
	return false, nil
}

// DeadLetter stores a raw payload that could not be turned into an event
func (s *Spool) DeadLetter(payload []byte, reason string) error {
	sum := sha256.Sum256(payload)
	key := "raw-" + hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(s.path(failedDir, key)); err == nil {
		return nil
	}
	if len(s.items)+s.failed >= s.opts.MaxEvents {
		return ErrFull
	}
	rec := struct {
		Payload    json.RawMessage `json:"payload"`
		ReceivedAt time.Time       `json:"received_at"`
		LastError  string          `json:"last_error"`
	}{payload, s.now(), reason}
	if !json.Valid(payload) {
		rec.Payload, _ = json.Marshal(string(payload))
	}
	if err := s.writeJSON(failedDir, key, rec); err != nil {
		return err
	}
	s.failed++
	return nil
}

// Pending returns the number of pending events
func (s *Spool) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// Failed returns the number of dead-lettered events
func (s *Spool) Failed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *Spool) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run delivers events until ctx is cancelled. An attempt interrupted by
// cancellation does not count and the event stays pending for the next run.
func (s *Spool) Run(ctx context.Context, p Processor) {
	for {
		key, rec, wait := s.next()
		if key == "" {
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-s.wake:
				t.Stop()
			case <-t.C:
			}
			continue
		}
		s.attempt(ctx, p, key, rec)
		if ctx.Err() != nil {
			return
		}
	}
}

// next returns the pending event with the earliest next attempt
func (s *Spool) next() (string, *record, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var (
		bestKey string
		best    *record
	)
	keys := make([]string, 0, len(s.items))
	for k := range s.items {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic tie-breaking
	for _, k := range keys {
		r := s.items[k]
		if best == nil || r.NextAttempt.Before(best.NextAttempt) ||
			(r.NextAttempt.Equal(best.NextAttempt) && r.ReceivedAt.Before(best.ReceivedAt)) {
			bestKey, best = k, r
		}
	}
	if best == nil {
		return "", nil, 0
	}
	return bestKey, best, best.NextAttempt.Sub(s.now())
}

func (s *Spool) attempt(ctx context.Context, p Processor, key string, rec *record) {
	ev := rec.Event
	logger := log.With().Str("external_id", ev.ExternalID()).Int("attempt", rec.Attempts+1).Logger()
	err := p.Process(ctx, &ev)
	if ctx.Err() != nil {
		logger.Info().Msg("Delivery interrupted by shutdown, event stays pending")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		if rmErr := os.Remove(s.path(pendingDir, key)); rmErr != nil && !os.IsNotExist(rmErr) {
			// Idempotent processor makes redelivery after restart safe
			logger.Error().Err(rmErr).Msg("Failed to remove delivered event from spool")
		}
		delete(s.items, key)
		return
	}

	rec.Attempts++
	rec.LastError = err.Error()
	if IsPermanent(err) || rec.Attempts >= s.opts.MaxAttempts {
		logger.Error().Err(err).Bool("permanent", IsPermanent(err)).Msg("Event delivery failed, moving to failed spool")
		if wErr := s.write(failedDir, key, rec); wErr != nil {
			logger.Error().Err(wErr).Msg("Failed to dead-letter event, keeping it pending")
			rec.NextAttempt = s.now().Add(s.opts.MaxBackoff)
			return
		}
		_ = os.Remove(s.path(pendingDir, key))
		delete(s.items, key)
		s.failed++
		return
	}
	rec.NextAttempt = s.now().Add(s.backoff(rec.Attempts))
	logger.Warn().Err(err).Time("next_attempt", rec.NextAttempt).Msg("Event delivery failed, will retry")
	if wErr := s.write(pendingDir, key, rec); wErr != nil {
		logger.Error().Err(wErr).Msg("Failed to persist retry state")
	}
}

func (s *Spool) backoff(attempts int) time.Duration {
	d := s.opts.BaseBackoff
	for i := 1; i < attempts; i++ {
		d *= 2
		if d >= s.opts.MaxBackoff {
			return s.opts.MaxBackoff
		}
	}
	return d
}

func (s *Spool) path(sub, key string) string {
	return filepath.Join(s.dir, sub, key+fileExt)
}

func (s *Spool) write(sub, key string, rec *record) error {
	return s.writeJSON(sub, key, rec)
}

// writeJSON atomically writes v: temp file, fsync, rename, fsync dir
func (s *Spool) writeJSON(sub, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Join(s.dir, sub)
	f, err := os.CreateTemp(dir, key+".*.tmp")
	if err != nil {
		return fmt.Errorf("spool write: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("spool write: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("spool sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("spool close: %w", err)
	}
	if err := os.Rename(tmp, s.path(sub, key)); err != nil {
		return fmt.Errorf("spool rename: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// permanentError marks errors that retrying cannot fix
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent wraps err so the spool does not retry it
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

// IsPermanent reports whether err was marked permanent
func IsPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}
