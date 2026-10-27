package fireflyiii

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

func init() { zerolog.SetGlobalLevel(zerolog.Disabled) }

func newTestClient(t *testing.T, url string) *Client {
	t.Helper()
	c, err := New(url, testToken, Options{HTTPClient: &http.Client{Timeout: 2 * time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func defaultAccounts() []account {
	return []account{
		assetAccount("1", "Mono UAH", "UAH", "UA000000000000000000000000001", "fbs.monobank:accUAH"),
		assetAccount("2", "Mono FOP", "UAH", "UA000000000000000000000000002", "fbs.monobank:accFOP"),
		assetAccount("3", "Cash", "UAH", "", ""),
	}
}

func TestNewValidatesURL(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "http://", `"http://x"`, "http://user:pw@host", "http://h/?q=1", "notaurl"} {
		if _, err := New(u, "t", Options{}); err == nil {
			t.Errorf("expected error for %q", u)
		}
	}
	if _, err := New("http://h", " ", Options{}); err == nil {
		t.Error("empty token accepted")
	}
	c, err := New("https://finance.example/ ", "t", Options{})
	if err != nil || c.baseURL != "https://finance.example/api/v1" {
		t.Errorf("got %v %v", c, err)
	}
}

func TestProcessCreatesWithdrawal(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	if err := c.Process(context.Background(), event(-12345)); err != nil {
		t.Fatal(err)
	}
	if f.storedCount() != 1 {
		t.Fatalf("stored %d", f.storedCount())
	}
	s := f.stored[0].Transactions[0]
	if s.SourceID != "1" || s.Amount != "123.45" || s.ExternalID != "accUAH:ZuHWzqkKGVo=" {
		t.Errorf("unexpected stored split %+v", s)
	}
	if f.accountCalls != 2 { // two pages of size 2
		t.Errorf("expected paginated account listing, got %d calls", f.accountCalls)
	}
}

func TestProcessAccepts201(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	f.postStatus, f.postBody, f.storeOnFailure = http.StatusCreated, `{"data":{"id":"7"}}`, true
	if err := newTestClient(t, srv.URL).Process(context.Background(), event(-1)); err != nil {
		t.Fatalf("201 must be success: %v", err)
	}
}

func TestProcessIdempotentOnRedelivery(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	for i := 0; i < 3; i++ {
		if err := c.Process(context.Background(), event(-100)); err != nil {
			t.Fatal(err)
		}
	}
	if f.storedCount() != 1 || f.postCalls != 1 {
		t.Fatalf("stored %d posts %d, want 1/1", f.storedCount(), f.postCalls)
	}
}

func TestProcessExactExternalIDMatch(t *testing.T) {
	// Fake search behaves like "contains": a stored id that merely contains
	// the wanted one must not count as existing.
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	long := event(-100)
	long.Transaction.ID = "ZuHWzqkKGVo=X"
	if err := c.Process(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	if err := c.Process(context.Background(), event(-100)); err != nil {
		t.Fatal(err)
	}
	if f.storedCount() != 2 {
		t.Fatalf("stored %d, want 2", f.storedCount())
	}
}

func TestProcessDuplicateHashIsSuccess(t *testing.T) {
	// Search does not see the transaction (e.g. lag), Firefly rejects the hash
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	if err := c.Process(context.Background(), event(-100)); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.stored[0].Transactions[0].ExternalID = "hidden"
	f.mu.Unlock()
	if err := c.Process(context.Background(), event(-100)); err != nil {
		t.Fatalf("duplicate hash must be treated as delivered: %v", err)
	}
	if f.postCalls != 2 || f.storedCount() != 1 {
		t.Fatalf("posts %d stored %d", f.postCalls, f.storedCount())
	}
}

func TestProcessResponseLostThenRetry(t *testing.T) {
	// Firefly stores the transaction but the client sees a failure
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	f.postStatus, f.storeOnFailure = http.StatusBadGateway, true
	c := newTestClient(t, srv.URL)
	err := c.Process(context.Background(), event(-100))
	if err == nil || queue.IsPermanent(err) {
		t.Fatalf("502 must be a transient error, got %v", err)
	}
	f.mu.Lock()
	f.postStatus = 0
	f.mu.Unlock()
	if err := c.Process(context.Background(), event(-100)); err != nil {
		t.Fatal(err)
	}
	if f.storedCount() != 1 {
		t.Fatalf("stored %d, want 1", f.storedCount())
	}
}

func TestProcessErrorClassification(t *testing.T) {
	cases := []struct {
		status    int
		body      string
		permanent bool
	}{
		{http.StatusUnprocessableEntity, `{"message":"The amount is invalid"}`, true},
		{http.StatusBadRequest, `bad`, true},
		{http.StatusNotFound, ``, true},
		{http.StatusInternalServerError, `oops`, false},
		{http.StatusServiceUnavailable, ``, false},
		{http.StatusTooManyRequests, ``, false},
		{http.StatusUnauthorized, ``, false},
		{http.StatusFound, ``, false},
	}
	for _, cs := range cases {
		f, srv := newFakeFirefly(t, defaultAccounts()...)
		f.postStatus, f.postBody = cs.status, cs.body
		err := newTestClient(t, srv.URL).Process(context.Background(), event(-100))
		var he *HTTPError
		if !errors.As(err, &he) || he.Status != cs.status {
			t.Errorf("%d: unexpected error %v", cs.status, err)
			continue
		}
		if queue.IsPermanent(err) != cs.permanent {
			t.Errorf("%d: permanent=%v want %v", cs.status, queue.IsPermanent(err), cs.permanent)
		}
	}
}

func TestErrorsDoNotLeakToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL)
	err := c.Ping(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) || strings.Contains(err.Error(), "Bearer") {
		t.Fatalf("unexpected error %v", err)
	}
	if len(err.Error()) > 700 {
		t.Errorf("error body must be truncated, len %d", len(err.Error()))
	}
	srv.Close()
	if err := c.Ping(context.Background()); err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("transport error %v", err)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	var hits int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer srv.Close()
	err := newTestClient(t, srv.URL).Ping(context.Background())
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusFound || hits != 0 {
		t.Fatalf("redirect followed or not reported: %v hits=%d", err, hits)
	}
}

func TestAccountListCached(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	for i := 0; i < 5; i++ {
		e := event(-100 - int64(i))
		e.Transaction.ID = "id" + string(rune('a'+i))
		if err := c.Process(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}
	if f.accountCalls != 2 { // one paginated listing
		t.Fatalf("account list fetched %d times, want one listing (2 pages)", f.accountCalls)
	}
}

func TestMissingMappingRefreshIsRateLimited(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	c := newTestClient(t, srv.URL)
	now := time.Unix(1700000000, 0)
	c.now = func() time.Time { return now }

	e := event(-100)
	e.AccountID = "accNEW"
	err := c.Process(context.Background(), e)
	if !errors.Is(err, ErrMappingNotFound) || queue.IsPermanent(err) {
		t.Fatalf("missing mapping must be a retryable error, got %v", err)
	}
	calls := f.accountCalls
	_ = c.Process(context.Background(), e)
	if f.accountCalls != calls {
		t.Fatal("unknown account must not refresh the list on every event")
	}

	// The user adds the mapping; after the refresh interval it is picked up
	f.mu.Lock()
	f.accounts = append(f.accounts, assetAccount("10", "New", "UAH", "", "fbs.monobank:accNEW"))
	f.mu.Unlock()
	now = now.Add(time.Minute)
	if err := c.Process(context.Background(), e); err != nil {
		t.Fatal(err)
	}
	if f.stored[0].Transactions[0].SourceID != "10" {
		t.Fatalf("wrong account %+v", f.stored[0].Transactions[0])
	}
}

func TestAmbiguousMappingNotDelivered(t *testing.T) {
	f, srv := newFakeFirefly(t,
		assetAccount("1", "A", "UAH", "", "fbs.monobank:accUAH"),
		assetAccount("2", "B", "UAH", "", "fbs.monobank:accUAH"),
	)
	err := newTestClient(t, srv.URL).Process(context.Background(), event(-100))
	if !errors.Is(err, ErrMappingAmbiguous) || f.postCalls != 0 {
		t.Fatalf("got %v posts %d", err, f.postCalls)
	}
}

func TestZeroAmountNotPosted(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	if err := newTestClient(t, srv.URL).Process(context.Background(), event(0)); err != nil {
		t.Fatal(err)
	}
	if f.postCalls != 0 || f.searchCalls != 0 {
		t.Fatal("zero amount must not reach Firefly")
	}
}

func TestInvalidEventIsPermanent(t *testing.T) {
	_, srv := newFakeFirefly(t, defaultAccounts()...)
	e := event(-100)
	e.Transaction.CurrencyCode = 840 // currency mismatch on UAH account
	if err := newTestClient(t, srv.URL).Process(context.Background(), e); !queue.IsPermanent(err) {
		t.Fatalf("expected permanent error, got %v", err)
	}
}

func TestSearchFailureBlocksCreation(t *testing.T) {
	f, srv := newFakeFirefly(t, defaultAccounts()...)
	f.searchStatus = http.StatusInternalServerError
	err := newTestClient(t, srv.URL).Process(context.Background(), event(-100))
	if err == nil || queue.IsPermanent(err) || f.postCalls != 0 {
		t.Fatalf("must not create without idempotency check: %v posts %d", err, f.postCalls)
	}
}

func TestProcessCancelled(t *testing.T) {
	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer srv.Close()
	defer close(block)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	err := newTestClient(t, srv.URL).Process(ctx, event(-100))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestMappedBankAccounts(t *testing.T) {
	inactive := assetAccount("3", "Old", "UAH", "", "fbs.monobank:accOld")
	off := false
	inactive.Attributes.Active = &off
	_, srv := newFakeFirefly(t,
		assetAccount("1", "Mono", "UAH", "", "fbs.monobank:accUAH"),
		assetAccount("2", "Cash", "UAH", "", ""),
		inactive,
		assetAccount("4", "Dup A", "USD", "", "fbs.monobank:accDup"),
		assetAccount("5", "Dup B", "USD", "", "fbs.monobank:accDup"),
	)
	ids, err := newTestClient(t, srv.URL).MappedBankAccounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "accUAH" {
		t.Fatalf("got %v, want only the active unambiguous mapping", ids)
	}
}
