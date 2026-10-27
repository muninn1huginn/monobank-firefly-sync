package queue

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

func init() { zerolog.SetGlobalLevel(zerolog.Disabled) }

func ev(id string) *dto.TransactionDTO {
	return &dto.TransactionDTO{AccountID: "acc", Transaction: dto.TransactionDTOTransaction{ID: id, Amount: -100}}
}

// fakeProcessor returns scripted results and records deliveries
type fakeProcessor struct {
	mu      sync.Mutex
	results map[string][]error
	calls   map[string]int
	done    chan string
	block   chan struct{}
}

func newFakeProcessor() *fakeProcessor {
	return &fakeProcessor{results: map[string][]error{}, calls: map[string]int{}, done: make(chan string, 100)}
}

func (p *fakeProcessor) Process(ctx context.Context, t *dto.TransactionDTO) error {
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.mu.Lock()
	id := t.Transaction.ID
	p.calls[id]++
	var err error
	if r := p.results[id]; len(r) > 0 {
		err, p.results[id] = r[0], r[1:]
	}
	p.mu.Unlock()
	p.done <- id
	return err
}

func (p *fakeProcessor) count(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[id]
}

func openTest(t *testing.T, dir string, opts Options) *Spool {
	t.Helper()
	if opts.BaseBackoff == 0 {
		opts.BaseBackoff = time.Millisecond
		opts.MaxBackoff = 4 * time.Millisecond
	}
	s, err := Open(dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func run(t *testing.T, s *Spool, p Processor) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx, p); close(done) }()
	return func() { cancel(); <-done }
}

func TestEnqueueIsDurableAndDeduplicated(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	dup, err := s.Enqueue(ev("a"))
	if err != nil || dup {
		t.Fatal(dup, err)
	}
	dup, err = s.Enqueue(ev("a"))
	if err != nil || !dup {
		t.Fatalf("redelivery must be detected: %v %v", dup, err)
	}
	if n := len(files(t, filepath.Join(dir, pendingDir))); n != 1 {
		t.Fatalf("pending files %d", n)
	}

	// Restart: event survives and is delivered once
	s2 := openTest(t, dir, Options{})
	if s2.Pending() != 1 {
		t.Fatalf("pending after reopen %d", s2.Pending())
	}
	p := newFakeProcessor()
	stop := run(t, s2, p)
	defer stop()
	waitFor(t, func() bool { return s2.Pending() == 0 })
	if p.count("a") != 1 || len(files(t, filepath.Join(dir, pendingDir))) != 0 {
		t.Fatal("event not delivered exactly once or not removed")
	}
}

func TestTransientErrorsRetriedWithBackoff(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{MaxAttempts: 5})
	p := newFakeProcessor()
	p.results["a"] = []error{errors.New("503"), errors.New("timeout")}
	stop := run(t, s, p)
	defer stop()
	_, _ = s.Enqueue(ev("a"))
	waitFor(t, func() bool { return s.Pending() == 0 })
	if p.count("a") != 3 || s.Failed() != 0 {
		t.Fatalf("calls %d failed %d", p.count("a"), s.Failed())
	}
}

func TestPermanentErrorDeadLettered(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{MaxAttempts: 5})
	p := newFakeProcessor()
	p.results["a"] = []error{Permanent(errors.New("bad payload"))}
	stop := run(t, s, p)
	defer stop()
	_, _ = s.Enqueue(ev("a"))
	waitFor(t, func() bool { return s.Failed() == 1 })
	if p.count("a") != 1 || s.Pending() != 0 {
		t.Fatalf("calls %d pending %d", p.count("a"), s.Pending())
	}
	names := files(t, filepath.Join(dir, failedDir))
	if len(names) != 1 {
		t.Fatalf("failed files %v", names)
	}
	b, _ := os.ReadFile(filepath.Join(dir, failedDir, names[0]))
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil || rec.LastError != "bad payload" || rec.Event.Transaction.ID != "a" {
		t.Fatalf("dead letter content %s", b)
	}
}

func TestAttemptsAreBounded(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{MaxAttempts: 3})
	p := newFakeProcessor()
	p.results["a"] = []error{errors.New("1"), errors.New("2"), errors.New("3"), errors.New("4")}
	stop := run(t, s, p)
	defer stop()
	_, _ = s.Enqueue(ev("a"))
	waitFor(t, func() bool { return s.Failed() == 1 })
	if p.count("a") != 3 {
		t.Fatalf("calls %d, want 3", p.count("a"))
	}
}

func TestFailingEventDoesNotBlockOthers(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{MaxAttempts: 3, BaseBackoff: time.Hour, MaxBackoff: time.Hour})
	p := newFakeProcessor()
	p.results["a"] = []error{errors.New("down")}
	stop := run(t, s, p)
	defer stop()
	_, _ = s.Enqueue(ev("a"))
	waitFor(t, func() bool { return p.count("a") == 1 })
	_, _ = s.Enqueue(ev("b"))
	waitFor(t, func() bool { return p.count("b") == 1 })
	if s.Pending() != 1 {
		t.Fatalf("pending %d", s.Pending())
	}
}

func TestCancellationKeepsEventPending(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	p := newFakeProcessor()
	p.block = make(chan struct{})
	stop := run(t, s, p)
	_, _ = s.Enqueue(ev("a"))
	time.Sleep(20 * time.Millisecond)
	stop() // returns only after Run exited
	if s.Pending() != 1 || s.Failed() != 0 {
		t.Fatalf("pending %d failed %d", s.Pending(), s.Failed())
	}
	s2 := openTest(t, dir, Options{})
	b, _ := os.ReadFile(filepath.Join(dir, pendingDir, Key(ev("a"))+fileExt))
	var rec record
	_ = json.Unmarshal(b, &rec)
	if s2.Pending() != 1 || rec.Attempts != 0 {
		t.Fatalf("interrupted attempt must not count: %+v", rec)
	}
}

func TestSpoolFull(t *testing.T) {
	s := openTest(t, t.TempDir(), Options{MaxEvents: 2})
	_, _ = s.Enqueue(ev("a"))
	_, _ = s.Enqueue(ev("b"))
	if _, err := s.Enqueue(ev("c")); !errors.Is(err, ErrFull) {
		t.Fatalf("expected ErrFull, got %v", err)
	}
	if dup, err := s.Enqueue(ev("a")); err != nil || !dup {
		t.Fatal("redelivery of a queued event must still be accepted when full")
	}
	if err := s.DeadLetter([]byte(`{}`), "x"); !errors.Is(err, ErrFull) {
		t.Fatalf("dead letter must respect capacity, got %v", err)
	}
}

func TestDeadLetterRaw(t *testing.T) {
	dir := t.TempDir()
	s := openTest(t, dir, Options{})
	if err := s.DeadLetter([]byte(`{"type":"StatementItem"}`), "invalid"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeadLetter([]byte(`{"type":"StatementItem"}`), "invalid"); err != nil {
		t.Fatal(err)
	}
	if s.Failed() != 1 || len(files(t, filepath.Join(dir, failedDir))) != 1 {
		t.Fatal("identical payloads must be stored once")
	}
}

func TestCorruptedFileMovedToFailed(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, pendingDir), 0o700)
	_ = os.WriteFile(filepath.Join(dir, pendingDir, "bad.json"), []byte("{"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, pendingDir, "x.123.tmp"), []byte("{"), 0o600)
	s := openTest(t, dir, Options{})
	if s.Pending() != 0 {
		t.Fatal("corrupted file loaded")
	}
	if _, err := os.Stat(filepath.Join(dir, failedDir, "bad.json")); err != nil {
		t.Fatal("corrupted file not moved to failed")
	}
}

func TestBackoff(t *testing.T) {
	s := &Spool{opts: Options{BaseBackoff: time.Second, MaxBackoff: 10 * time.Second}}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second, 10 * time.Second}
	for i, w := range want {
		if got := s.backoff(i + 1); got != w {
			t.Errorf("backoff(%d)=%v want %v", i+1, got, w)
		}
	}
	if got := s.backoff(1000); got != 10*time.Second {
		t.Errorf("no overflow expected, got %v", got)
	}
}

func TestPermanentHelpers(t *testing.T) {
	base := errors.New("x")
	if Permanent(nil) != nil || IsPermanent(base) || !IsPermanent(Permanent(base)) || !errors.Is(Permanent(base), base) {
		t.Fatal("permanent helpers broken")
	}
}
