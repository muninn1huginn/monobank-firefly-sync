package mono

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	defaultAPIURL   = "https://api.monobank.ua"
	webhookAPIPath  = "/personal/webhook"
	registerTimeout = 30 * time.Second
)

// Registrar sets the personal webhook URL in Monobank.
// Registering replaces any webhook currently configured for the token.
type Registrar struct {
	APIURL   string
	Token    string
	HTTP     *http.Client
	Attempts int
	Backoff  time.Duration
}

// NewRegistrar returns a registrar for the production Monobank API
func NewRegistrar(token string) *Registrar {
	return &Registrar{
		APIURL:   defaultAPIURL,
		Token:    token,
		HTTP:     &http.Client{Timeout: registerTimeout},
		Attempts: 5,
		Backoff:  70 * time.Second, // Monobank rate-limits personal API calls
	}
}

// Register sets webhookURL, retrying transient failures. Monobank validates
// the URL with a GET request, so the server must already be listening.
func (r *Registrar) Register(ctx context.Context, webhookURL string) error {
	var err error
	for attempt := 1; attempt <= r.Attempts; attempt++ {
		var retry bool
		retry, err = r.registerOnce(ctx, webhookURL)
		if err == nil {
			return nil
		}
		if !retry || attempt == r.Attempts {
			break
		}
		log.Warn().Err(err).Int("attempt", attempt).Msg("Webhook registration failed, retrying")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(r.Backoff):
		}
	}
	return err
}

func (r *Registrar) registerOnce(ctx context.Context, webhookURL string) (retry bool, err error) {
	body, err := json.Marshal(struct {
		WebHookURL string `json:"webHookUrl"`
	}{webhookURL})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.APIURL+webhookAPIPath, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Token", r.Token)
	resp, err := r.HTTP.Do(req)
	if err != nil {
		return ctx.Err() == nil, fmt.Errorf("monobank webhook registration: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode == http.StatusOK {
		return false, nil
	}
	retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
	return retry, fmt.Errorf("monobank webhook registration: status %d: %s", resp.StatusCode, bytes.TrimSpace(respBody))
}
