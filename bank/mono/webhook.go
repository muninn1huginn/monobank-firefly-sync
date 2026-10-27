package mono

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

// WebhookPathPrefix is the path under which the secret webhook endpoint lives
const WebhookPathPrefix = "/webhook/"

// MaxWebhookBodyBytes bounds webhook payloads; real events are ~1 KiB
const MaxWebhookBodyBytes = 64 << 10

// Enqueuer durably accepts events for asynchronous delivery
type Enqueuer interface {
	Enqueue(trans *dto.TransactionDTO) (duplicate bool, err error)
	// DeadLetter stores a payload that cannot be processed for manual review
	DeadLetter(payload []byte, reason string) error
}

// WebhookHandler receives Monobank personal API webhooks.
//
// Monobank does not sign personal webhooks, so the endpoint is authenticated
// by a long secret path segment compared in constant time. Monobank verifies
// the URL with a GET that must return exactly 200 and expects 200 for every
// POST within 5s; it retries after 60s and 600s and disables the webhook after
// the third failure. Events are therefore persisted to the spool and
// acknowledged immediately; delivery to Firefly III happens asynchronously.
type WebhookHandler struct {
	secret []byte
	queue  Enqueuer
	now    func() time.Time
}

// NewWebhookHandler returns a handler to be mounted at WebhookPathPrefix
func NewWebhookHandler(secret string, q Enqueuer) *WebhookHandler {
	return &WebhookHandler{secret: []byte(secret), queue: q, now: time.Now}
}

func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	given := strings.TrimPrefix(r.URL.Path, WebhookPathPrefix)
	if len(h.secret) == 0 || subtle.ConstantTimeCompare([]byte(given), h.secret) != 1 {
		http.NotFound(w, r)
		return
	}

	switch r.Method {
	case http.MethodGet, http.MethodHead:
		// Monobank URL validation probe
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodPost:
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			log.Warn().Int64("limit", mbe.Limit).Msg("Webhook payload too large")
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		log.Warn().Err(err).Msg("Failed to read webhook body")
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	event := WebhookStatementItem{}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&event); err != nil || dec.More() {
		log.Warn().Msg("Webhook payload is not a single valid JSON object")
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if event.TransactionType != webhookTypeStatementItem {
		// Acknowledge: a non-200 makes Monobank retry and eventually disable the webhook
		log.Warn().Str("type", truncateLog(event.TransactionType)).Msg("Ignoring unsupported webhook event type")
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := event.Validate(h.now()); err != nil {
		// The request carried the secret, so it is most likely a genuine event
		// we cannot interpret. Keep it for review and acknowledge, because
		// repeated non-200 responses make Monobank disable the webhook.
		if dlErr := h.queue.DeadLetter(body, err.Error()); dlErr != nil {
			log.Error().Err(dlErr).Msg("Failed to dead-letter invalid statement item")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		log.Error().Err(err).Msg("Invalid statement item moved to failed spool")
		w.WriteHeader(http.StatusOK)
		return
	}

	trans := event.ToTransactionDTO()
	logger := log.With().Str("external_id", trans.ExternalID()).Logger()
	duplicate, err := h.queue.Enqueue(trans)
	switch {
	case errors.Is(err, queue.ErrFull):
		logger.Error().Msg("Spool is full, asking monobank to retry later")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	case err != nil:
		logger.Error().Err(err).Msg("Failed to persist webhook event")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	case duplicate:
		logger.Info().Msg("Duplicate webhook delivery, already queued")
	default:
		logger.Info().Msg("Webhook event queued")
	}
	w.WriteHeader(http.StatusOK)
}

func truncateLog(s string) string {
	if len(s) > 64 {
		return s[:64]
	}
	return s
}
