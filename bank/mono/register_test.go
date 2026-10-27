package mono

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testRegistrar(url string) *Registrar {
	return &Registrar{APIURL: url, Token: "mono-token", HTTP: &http.Client{Timeout: time.Second}, Attempts: 3, Backoff: time.Millisecond}
}

func TestRegisterSuccessAfterRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/personal/webhook" || r.Method != http.MethodPost || r.Header.Get("X-Token") != "mono-token" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		var body struct {
			WebHookURL string `json:"webHookUrl"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.WebHookURL != "https://x/webhook/s" {
			t.Errorf("body %+v %v", body, err)
		}
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := testRegistrar(srv.URL).Register(context.Background(), "https://x/webhook/s"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls %d", calls)
	}
}

func TestRegisterClientErrorNotRetried(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errorDescription":"webhook url check failed"}`))
	}))
	defer srv.Close()
	err := testRegistrar(srv.URL).Register(context.Background(), "https://x/webhook/s")
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "mono-token") || calls != 1 {
		t.Fatalf("err %v calls %d", err, calls)
	}
}

func TestRegisterGivesUpAndCancels(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := testRegistrar(srv.URL).Register(context.Background(), "u"); err == nil || calls != 3 {
		t.Fatalf("err %v calls %d", err, calls)
	}

	r := testRegistrar(srv.URL)
	r.Backoff = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	start := time.Now()
	if err := r.Register(ctx, "u"); err != context.Canceled || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel not honoured: %v", err)
	}
}
