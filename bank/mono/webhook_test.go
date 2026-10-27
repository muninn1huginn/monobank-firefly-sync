package mono

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

func init() { zerolog.SetGlobalLevel(zerolog.Disabled) }

const secret = "s3cr3t-path-0123456789abcdefghijklmn"

type fakeQueue struct {
	mu     sync.Mutex
	events []*dto.TransactionDTO
	seen   map[string]bool
	dead   []string
	err    error
}

func (q *fakeQueue) Enqueue(t *dto.TransactionDTO) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return false, q.err
	}
	if q.seen == nil {
		q.seen = map[string]bool{}
	}
	if q.seen[t.ExternalID()] {
		return true, nil
	}
	q.seen[t.ExternalID()] = true
	q.events = append(q.events, t)
	return false, nil
}

func (q *fakeQueue) DeadLetter(p []byte, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return q.err
	}
	q.dead = append(q.dead, reason)
	return nil
}

const validPayload = `{"type":"StatementItem","data":{"account":"accUAH","statementItem":{
"id":"ZuHWzqkKGVo=","time":1700000000,"description":"Покупка щастя","mcc":7997,"originalMcc":7997,
"hold":false,"amount":-95000,"operationAmount":-95000,"currencyCode":980,"commissionRate":0,
"cashbackAmount":19000,"balance":10050000,"comment":"За каву","receiptId":"XXXX-XXXX-XXXX-XXXX"}}}`

func newHandler(q *fakeQueue) *WebhookHandler {
	h := NewWebhookHandler(secret, q)
	h.now = func() time.Time { return time.Unix(1700000100, 0) }
	return h
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWebhookSecretPath(t *testing.T) {
	q := &fakeQueue{}
	h := newHandler(q)
	for _, p := range []string{"/webhook/", "/webhook/wrong", "/webhook/" + secret + "x", "/webhook/" + secret[:10], "/webhook/" + secret + "/"} {
		if rec := do(h, http.MethodPost, p, validPayload); rec.Code != http.StatusNotFound {
			t.Errorf("%s: code %d", p, rec.Code)
		}
	}
	if len(q.events) != 0 {
		t.Fatal("event accepted with a wrong secret")
	}
	if rec := do(NewWebhookHandler("", q), http.MethodGet, "/webhook/", ""); rec.Code != http.StatusNotFound {
		t.Fatal("empty secret must never authenticate")
	}
}

func TestWebhookMethods(t *testing.T) {
	h := newHandler(&fakeQueue{})
	path := "/webhook/" + secret
	if rec := do(h, http.MethodGet, path, ""); rec.Code != http.StatusOK {
		t.Errorf("GET validation probe: %d", rec.Code)
	}
	if rec := do(h, http.MethodHead, path, ""); rec.Code != http.StatusOK {
		t.Errorf("HEAD: %d", rec.Code)
	}
	for _, m := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		rec := do(h, m, path, validPayload)
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") == "" {
			t.Errorf("%s: %d", m, rec.Code)
		}
	}
}

func TestWebhookValidEventQueued(t *testing.T) {
	q := &fakeQueue{}
	rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, validPayload)
	if rec.Code != http.StatusOK || len(q.events) != 1 {
		t.Fatalf("code %d events %d", rec.Code, len(q.events))
	}
	e := q.events[0]
	if e.ExternalID() != "accUAH:ZuHWzqkKGVo=" || e.Transaction.Amount != -95000 || e.Transaction.CurrencyCode != 980 ||
		e.Transaction.Comment != "За каву" || !e.Transaction.Time.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("unexpected event %+v", e)
	}
}

func TestWebhookDuplicateDelivery(t *testing.T) {
	q := &fakeQueue{}
	h := newHandler(q)
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- do(h, http.MethodPost, "/webhook/"+secret, validPayload).Code
		}()
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != http.StatusOK {
			t.Fatalf("duplicate delivery must be acknowledged, got %d", c)
		}
	}
	if len(q.events) != 1 {
		t.Fatalf("queued %d events, want 1", len(q.events))
	}
}

func TestWebhookMalformed(t *testing.T) {
	cases := map[string]string{
		"empty":     ``,
		"not json":  `hello`,
		"truncated": `{"type":"StatementItem","data":{`,
		"array":     `[1,2]`,
		"trailing":  validPayload + `{}`,
		"bad types": `{"type":"StatementItem","data":{"account":1}}`,
	}
	for name, body := range cases {
		q := &fakeQueue{}
		rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, body)
		if rec.Code != http.StatusBadRequest || len(q.events) != 0 {
			t.Errorf("%s: code %d events %d", name, rec.Code, len(q.events))
		}
	}
}

func TestWebhookTooLarge(t *testing.T) {
	q := &fakeQueue{}
	body := `{"type":"StatementItem","x":"` + strings.Repeat("a", MaxWebhookBodyBytes) + `"}`
	if rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, body); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestWebhookUnsupportedTypeAcknowledged(t *testing.T) {
	q := &fakeQueue{}
	rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, `{"type":"Other","data":{}}`)
	if rec.Code != http.StatusOK || len(q.events) != 0 || len(q.dead) != 0 {
		t.Fatalf("code %d", rec.Code)
	}
}

func TestWebhookInvalidItemDeadLettered(t *testing.T) {
	cases := map[string]string{
		"missing id":     strings.Replace(validPayload, `"id":"ZuHWzqkKGVo="`, `"id":""`, 1),
		"bad account":    strings.Replace(validPayload, `"account":"accUAH"`, `"account":"a b"`, 1),
		"no time":        strings.Replace(validPayload, `"time":1700000000`, `"time":0`, 1),
		"future time":    strings.Replace(validPayload, `"time":1700000000`, `"time":1900000000`, 1),
		"bad currency":   strings.Replace(validPayload, `"currencyCode":980`, `"currencyCode":0`, 1),
		"huge currency":  strings.Replace(validPayload, `"currencyCode":980`, `"currencyCode":100000`, 1),
		"no account key": `{"type":"StatementItem","data":{"statementItem":{"id":"x","time":1700000000,"currencyCode":980}}}`,
	}
	for name, body := range cases {
		q := &fakeQueue{}
		rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, body)
		if rec.Code != http.StatusOK || len(q.events) != 0 || len(q.dead) != 1 {
			t.Errorf("%s: code %d events %d dead %d", name, rec.Code, len(q.events), len(q.dead))
		}
	}
}

func TestWebhookQueueErrors(t *testing.T) {
	q := &fakeQueue{err: queue.ErrFull}
	if rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, validPayload); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("full: %d", rec.Code)
	}
	q = &fakeQueue{err: errors.New("disk full")}
	rec := do(newHandler(q), http.MethodPost, "/webhook/"+secret, validPayload)
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "disk") {
		t.Errorf("io error: %d %q", rec.Code, rec.Body.String())
	}
}
