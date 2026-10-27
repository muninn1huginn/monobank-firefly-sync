package mono

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestStatementClient(url string) *StatementClient {
	return &StatementClient{APIURL: url, Token: "tok", HTTP: http.DefaultClient, MinInterval: time.Millisecond, Attempts: 3}
}

func TestStatementPagesAndRetries(t *testing.T) {
	var (
		mu    sync.Mutex
		calls []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != "tok" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		calls = append(calls, r.URL.Path)
		n := len(calls)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"errorDescription":"Too many requests"}`)
			return
		}
		parts := strings.Split(r.URL.Path, "/")
		to, _ := strconv.ParseInt(parts[len(parts)-1], 10, 64)
		size := statementPageSize
		if n == 3 {
			size = 2 // second page is the last one
		}
		items := make([]StatementItem, size)
		for i := range items {
			items[i] = StatementItem{ID: fmt.Sprintf("p%d-%d", n, i), Time: to - int64(i)}
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	defer srv.Close()

	c := newTestStatementClient(srv.URL)
	from, to := time.Unix(1_700_000_000, 0), time.Unix(1_700_100_000, 0)
	items, err := c.Statement(context.Background(), "acc", from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != statementPageSize+2 {
		t.Fatalf("got %d items", len(items))
	}
	if len(calls) != 3 {
		t.Fatalf("expected 429 retry and two pages, got calls %v", calls)
	}
	wantSecond := fmt.Sprintf("/personal/statement/acc/%d/%d", from.Unix(), to.Unix()-statementPageSize+1)
	if calls[2] != wantSecond {
		t.Fatalf("second page %q, want %q", calls[2], wantSecond)
	}
}

func TestStatementRejectsLongRange(t *testing.T) {
	c := newTestStatementClient("http://127.0.0.1:1")
	from := time.Unix(1_700_000_000, 0)
	if _, err := c.Statement(context.Background(), "acc", from, from.Add(MaxStatementRange+time.Second)); err == nil {
		t.Fatal("expected error")
	}
}

func TestStatementPermanentError(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	from := time.Unix(1_700_000_000, 0)
	if _, err := newTestStatementClient(srv.URL).Statement(context.Background(), "acc", from, from.Add(time.Hour)); err == nil {
		t.Fatal("expected error")
	}
	if calls != 1 {
		t.Fatalf("400 must not be retried, got %d calls", calls)
	}
}
