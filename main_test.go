package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/muninn1huginn/monobank-firefly-sync/dest/fireflyiii"
	"github.com/muninn1huginn/monobank-firefly-sync/queue"
)

const (
	e2eSecret = "e2e-secret-0123456789abcdefghijklmnop"
	e2eToken  = "e2e-token"
)

func init() { zerolog.SetGlobalLevel(zerolog.Disabled) }

// firefly is a minimal Firefly III: accounts, exact external_id search, create
type firefly struct {
	mu         sync.Mutex
	created    map[string]bool // external ids
	posts      int
	hangFirstN int // POSTs that store but respond after the client timeout
	release    chan struct{}
}

func (f *firefly) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+e2eToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/api/v1/accounts":
		fmt.Fprint(w, `{"data":[{"id":"1","attributes":{"name":"Mono","type":"asset","active":true,
			"notes":"fbs.monobank:accUAH","currency_code":"UAH"}}],"meta":{"pagination":{"total_pages":1}}}`)
	case "/api/v1/search/transactions":
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Query().Get("query"), `external_id_is:"`), `"`)
		f.mu.Lock()
		found := f.created[id]
		f.mu.Unlock()
		if found {
			fmt.Fprintf(w, `{"data":[{"id":"5","attributes":{"transactions":[{"external_id":%q}]}}]}`, id)
			return
		}
		fmt.Fprint(w, `{"data":[]}`)
	case "/api/v1/transactions":
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Transactions []struct {
				ExternalID string `json:"external_id"`
			} `json:"transactions"`
		}
		_ = json.Unmarshal(body, &req)
		f.mu.Lock()
		f.posts++
		f.created[req.Transactions[0].ExternalID] = true
		hang := f.hangFirstN > 0
		f.hangFirstN--
		f.mu.Unlock()
		if hang {
			<-f.release // client times out; transaction is already stored
		}
		fmt.Fprint(w, `{"data":{"id":"5"}}`)
	default:
		http.NotFound(w, r)
	}
}

const e2ePayload = `{"type":"StatementItem","data":{"account":"accUAH","statementItem":{
"id":"tx1","time":%d,"description":"Coffee","amount":-5000,"operationAmount":-5000,"currencyCode":980}}}`

func TestEndToEndDuplicateDeliveriesAndLostResponse(t *testing.T) {
	ff := &firefly{created: map[string]bool{}, hangFirstN: 1, release: make(chan struct{})}
	ffSrv := httptest.NewServer(ff)
	defer ffSrv.Close()
	defer close(ff.release)

	client, err := fireflyiii.New(ffSrv.URL, e2eToken, fireflyiii.Options{HTTPClient: &http.Client{Timeout: 200 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	spool, err := queue.Open(t.TempDir(), queue.Options{BaseBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(newMux(e2eSecret, spool))
	defer app.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { spool.Run(ctx, client); close(done) }()
	defer func() { cancel(); <-done }()

	// Monobank URL validation probe and health check
	for _, p := range []string{"/webhook/" + e2eSecret, "/healthz"} {
		resp, err := http.Get(app.URL + p)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: %v %v", p, resp, err)
		}
		resp.Body.Close()
	}

	// Monobank redelivers the same event (e.g. 60s/600s retries) concurrently
	payload := fmt.Sprintf(e2ePayload, time.Now().Unix())
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(app.URL+"/webhook/"+e2eSecret, "application/json", strings.NewReader(payload))
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Errorf("POST: %v %v", resp, err)
				return
			}
			resp.Body.Close()
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(5 * time.Second)
	for spool.Pending() > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("event not delivered, pending %d", spool.Pending())
		}
		time.Sleep(10 * time.Millisecond)
	}
	ff.mu.Lock()
	defer ff.mu.Unlock()
	if ff.posts != 1 || len(ff.created) != 1 || !ff.created["accUAH:tx1"] {
		t.Fatalf("want exactly one created transaction, posts=%d created=%v", ff.posts, ff.created)
	}
	if spool.Failed() != 0 {
		t.Fatalf("failed %d", spool.Failed())
	}

	// Wrong secret never reaches the spool
	resp, err := http.Post(app.URL+"/webhook/nope", "application/json", strings.NewReader(payload))
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong secret: %v %v", resp, err)
	}
	resp.Body.Close()
}
