// Package fireflyiii delivers bank transactions to a Firefly III instance.
package fireflyiii

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

const (
	maxResponseBytes   = 4 << 20
	maxErrorBodyBytes  = 512
	maxAccountPages    = 100
	accountsPageLimit  = 100
	defaultHTTPTimeout = 30 * time.Second
)

// Options tune the client; zero values select defaults
type Options struct {
	HTTPClient *http.Client
	// AccountCacheTTL is how long the account mapping is reused
	AccountCacheTTL time.Duration
	// MinAccountRefresh limits refreshes triggered by unknown accounts
	MinAccountRefresh time.Duration
}

// Client is a Firefly III API client implementing queue.Processor
type Client struct {
	http    *http.Client
	baseURL string
	token   string

	cacheTTL   time.Duration
	minRefresh time.Duration
	now        func() time.Time

	mu       sync.Mutex
	idx      *accountIndex
	loadedAt time.Time
}

// New validates the base URL and returns a client
func New(baseURL, token string, opts Options) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(baseURL), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("firefly-iii URL must be http(s)://host[:port][/path] without credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("firefly-iii URL must not contain query or fragment")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("firefly-iii token is empty")
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultHTTPTimeout}
	}
	// Never follow redirects: a POST would silently turn into a GET and the
	// token must not be sent anywhere but the configured host.
	hcCopy := *hc
	hcCopy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if opts.AccountCacheTTL <= 0 {
		opts.AccountCacheTTL = 10 * time.Minute
	}
	if opts.MinAccountRefresh <= 0 {
		opts.MinAccountRefresh = 30 * time.Second
	}
	return &Client{
		http:       &hcCopy,
		baseURL:    u.String() + apiPath,
		token:      token,
		cacheTTL:   opts.AccountCacheTTL,
		minRefresh: opts.MinAccountRefresh,
		now:        time.Now,
	}, nil
}

// Ping verifies the URL and token
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodGet, aboutPath, nil, nil)
	return err
}

// Process creates the Firefly III transaction for an event exactly once.
//
// Idempotency relies on two Firefly III mechanisms:
//  1. a lookup of the external_id via the search API before creating, which
//     covers redeliveries and the case where a previous request succeeded but
//     its response was lost;
//  2. error_if_duplicate_hash, which makes Firefly reject a byte-identical
//     submission (HTTP 422 "Duplicate of transaction #N"), covering the race
//     the lookup cannot see. Firefly also matches deleted transactions here.
//
// Events are processed by a single worker, so there are no concurrent
// submissions of the same event from this process.
func (c *Client) Process(ctx context.Context, t *dto.TransactionDTO) error {
	logger := log.With().Str("external_id", t.ExternalID()).Logger()

	src, idx, err := c.resolveAccount(ctx, t.AccountID)
	if err != nil {
		return classify(err)
	}
	p, err := buildTransaction(t, src, idx)
	if err != nil {
		return queue.Permanent(err)
	}
	if p.skipReason != "" {
		logger.Info().Str("reason", p.skipReason).Msg("Transaction skipped")
		return nil
	}

	groupID, err := c.findByExternalID(ctx, t.ExternalID())
	if err != nil {
		return classify(err)
	}
	if groupID != "" {
		logger.Info().Str("firefly_group_id", groupID).Msg("Transaction already exists, skipping")
		return nil
	}

	body, err := json.Marshal(p.store)
	if err != nil {
		return queue.Permanent(err)
	}
	resp, err := c.do(ctx, http.MethodPost, transactionsPath, nil, body)
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) && he.Status == http.StatusUnprocessableEntity && strings.Contains(he.Body, duplicateHashErrorText) {
			logger.Info().Msg("Firefly III reports duplicate transaction hash, treating as delivered")
			return nil
		}
		return classify(err)
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(resp, &created)
	logger.Info().Str("type", p.store.Transactions[0].Type).Str("firefly_group_id", created.Data.ID).Msg("Transaction created")
	return nil
}

// classify marks errors that retrying cannot fix as permanent
func classify(err error) error {
	var he *HTTPError
	if errors.As(err, &he) && !he.retryable() {
		return queue.Permanent(err)
	}
	return err
}

// resolveAccount returns the mapped account using a cached account index.
// An unknown account triggers a rate-limited refresh, so new mappings are
// picked up without restarting and without listing accounts per event.
func (c *Client) resolveAccount(ctx context.Context, bankID string) (mappedAccount, *accountIndex, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.idx == nil || now.Sub(c.loadedAt) >= c.cacheTTL {
		if err := c.refreshLocked(ctx); err != nil {
			return mappedAccount{}, nil, err
		}
	}
	m, err := c.idx.lookup(bankID)
	if err != nil && errors.Is(err, ErrMappingNotFound) && now.Sub(c.loadedAt) >= c.minRefresh {
		if rErr := c.refreshLocked(ctx); rErr != nil {
			return mappedAccount{}, nil, rErr
		}
		m, err = c.idx.lookup(bankID)
	}
	if err != nil {
		return mappedAccount{}, nil, err
	}
	return m, c.idx, nil
}

// MappedBankAccounts returns the bank account ids mapped to active Firefly III
// accounts. It refreshes the mapping, so new mappings are picked up at once.
func (c *Client) MappedBankAccounts(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.refreshLocked(ctx); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(c.idx.byBankID))
	for id, m := range c.idx.byBankID {
		if m.Active {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (c *Client) refreshLocked(ctx context.Context) error {
	list, err := c.listAssetAccounts(ctx)
	if err != nil {
		return err
	}
	c.idx = newAccountIndex(list)
	c.loadedAt = c.now()
	log.Debug().Int("mapped_accounts", len(c.idx.byBankID)).Msg("Firefly III account mapping refreshed")
	return nil
}

func (c *Client) listAssetAccounts(ctx context.Context) ([]account, error) {
	var all []account
	for page := 1; page <= maxAccountPages; page++ {
		q := url.Values{}
		q.Set("type", "asset")
		q.Set("page", strconv.Itoa(page))
		q.Set("limit", strconv.Itoa(accountsPageLimit))
		body, err := c.do(ctx, http.MethodGet, accountsPath, q, nil)
		if err != nil {
			return nil, err
		}
		var r accountsResponse
		if err := json.Unmarshal(body, &r); err != nil {
			return nil, fmt.Errorf("decode accounts page %d: %w", page, err)
		}
		all = append(all, r.Data...)
		if len(r.Data) == 0 || page >= r.Meta.Pagination.TotalPages {
			return all, nil
		}
	}
	return nil, fmt.Errorf("account list exceeds %d pages", maxAccountPages)
}

// findByExternalID returns the id of a transaction group with this exact external id
func (c *Client) findByExternalID(ctx context.Context, externalID string) (string, error) {
	if strings.ContainsAny(externalID, "\"\\ \t\r\n") {
		return "", queue.Permanent(fmt.Errorf("%w: external id contains unsafe characters", ErrInvalidEvent))
	}
	q := url.Values{}
	q.Set("query", `external_id_is:"`+externalID+`"`)
	q.Set("limit", "10")
	body, err := c.do(ctx, http.MethodGet, searchPath, q, nil)
	if err != nil {
		return "", err
	}
	var r searchResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return "", fmt.Errorf("decode search response: %w", err)
	}
	for _, g := range r.Data {
		for _, s := range g.Attributes.Transactions {
			if s.ExternalID == externalID {
				return g.ID, nil
			}
		}
	}
	return "", nil
}

// do performs a request and returns the body of a 2xx response. The body is
// always drained and closed; errors never contain the token.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body []byte) ([]byte, error) {
	u := c.baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("firefly-iii %s %s: %w", method, path, unwrapURLError(err))
	}
	defer resp.Body.Close()
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Body: sanitizeBody(respBody)}
	}
	if readErr != nil {
		return nil, fmt.Errorf("firefly-iii %s %s: read body: %w", method, path, readErr)
	}
	if len(respBody) > maxResponseBytes {
		return nil, fmt.Errorf("firefly-iii %s %s: response too large", method, path)
	}
	return respBody, nil
}

// unwrapURLError drops the URL (which may carry query values) from transport errors
func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func sanitizeBody(b []byte) string {
	if !utf8.Valid(b) {
		return fmt.Sprintf("<%d bytes of binary data>", len(b))
	}
	s := strings.Join(strings.Fields(string(b)), " ")
	return truncate(s, maxErrorBodyBytes)
}
