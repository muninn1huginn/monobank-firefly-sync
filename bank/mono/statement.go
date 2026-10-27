package mono

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	statementAPIPath = "/personal/statement"
	// MaxStatementRange is the longest period one statement request may cover
	MaxStatementRange = 31*24*time.Hour + time.Hour
	// statementPageSize is the maximum number of items Monobank returns per request
	statementPageSize     = 500
	maxStatementBodyBytes = 8 << 20
)

// StatementClient reads account statements from the Monobank personal API.
// Monobank allows one statement request per 60 s per token, so requests are
// spaced by MinInterval and 429 responses are retried after it.
type StatementClient struct {
	APIURL      string
	Token       string
	HTTP        *http.Client
	MinInterval time.Duration
	// Attempts per request for rate-limited or transient failures
	Attempts int

	mu       sync.Mutex
	lastCall time.Time
}

// NewStatementClient returns a client for the production Monobank API
func NewStatementClient(token string) *StatementClient {
	return &StatementClient{
		APIURL:      defaultAPIURL,
		Token:       token,
		HTTP:        &http.Client{Timeout: registerTimeout},
		MinInterval: 61 * time.Second,
		Attempts:    5,
	}
}

// Statement returns the items of account with from <= time <= to, newest
// first. Ranges longer than one page are fetched page by page.
func (c *StatementClient) Statement(ctx context.Context, account string, from, to time.Time) ([]StatementItem, error) {
	if to.Sub(from) > MaxStatementRange {
		return nil, fmt.Errorf("monobank statement: range %s exceeds %s", to.Sub(from), MaxStatementRange)
	}
	fromUnix, toUnix := from.Unix(), to.Unix()
	var all []StatementItem
	for {
		page, err := c.fetch(ctx, account, fromUnix, toUnix)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < statementPageSize {
			return all, nil
		}
		// Items are sorted newest first: continue below the oldest one.
		// Items sharing its second are fetched twice and deduplicated later.
		next := page[len(page)-1].Time
		if next >= toUnix {
			next = toUnix - 1
		}
		if next < fromUnix {
			return all, nil
		}
		toUnix = next
	}
}

func (c *StatementClient) fetch(ctx context.Context, account string, from, to int64) ([]StatementItem, error) {
	url := fmt.Sprintf("%s%s/%s/%d/%d", c.APIURL, statementAPIPath, account, from, to)
	var err error
	for attempt := 1; attempt <= c.Attempts; attempt++ {
		if wErr := c.waitTurn(ctx); wErr != nil {
			return nil, wErr
		}
		var (
			items []StatementItem
			retry bool
		)
		items, retry, err = c.fetchOnce(ctx, url)
		if err == nil {
			return items, nil
		}
		if !retry || ctx.Err() != nil {
			break
		}
		log.Warn().Err(err).Int("attempt", attempt).Msg("Monobank statement request failed, retrying")
	}
	return nil, err
}

// waitTurn blocks until MinInterval has passed since the previous request
func (c *StatementClient) waitTurn(ctx context.Context) error {
	c.mu.Lock()
	wait := time.Until(c.lastCall.Add(c.MinInterval))
	c.mu.Unlock()
	if wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	c.mu.Lock()
	c.lastCall = time.Now()
	c.mu.Unlock()
	return nil
}

func (c *StatementClient) fetchOnce(ctx context.Context, url string) (items []StatementItem, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("X-Token", c.Token)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, fmt.Errorf("monobank statement: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStatementBodyBytes))
	if err != nil {
		return nil, true, fmt.Errorf("monobank statement: read body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if len(body) > 256 {
			body = body[:256]
		}
		return nil, retry, fmt.Errorf("monobank statement: status %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	if err := json.Unmarshal(body, &items); err != nil {
		return nil, false, fmt.Errorf("monobank statement: decode: %w", err)
	}
	return items, false, nil
}
