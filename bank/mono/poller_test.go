package mono

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/muninn1huginn/monobank-firefly-sync/bank/dto"
)

type fakeAccounts struct {
	ids []string
	err error
}

func (f *fakeAccounts) MappedBankAccounts(context.Context) ([]string, error) { return f.ids, f.err }

type statementCall struct{ from, to time.Time }

// fakeStatement serves items whose time falls into the requested range
type fakeStatement struct {
	items []StatementItem // newest first
	calls []statementCall
	err   error
}

func (f *fakeStatement) Statement(_ context.Context, _ string, from, to time.Time) ([]StatementItem, error) {
	f.calls = append(f.calls, statementCall{from, to})
	if f.err != nil {
		return nil, f.err
	}
	var out []StatementItem
	for _, it := range f.items {
		if it.Time >= from.Unix() && it.Time <= to.Unix() {
			out = append(out, it)
		}
	}
	return out, nil
}

// countingQueue counts Enqueue calls, including duplicates
type countingQueue struct {
	fakeQueue
	calls int
}

func (q *countingQueue) Enqueue(t *dto.TransactionDTO) (bool, error) {
	q.calls++
	return q.fakeQueue.Enqueue(t)
}

func item(id string, t time.Time) StatementItem {
	return StatementItem{ID: id, Time: t.Unix(), Amount: -100, OperationAmount: -100, CurrencyCode: 980, Description: id}
}

func TestPollerBackfillThenIncremental(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	stmt := &fakeStatement{items: []StatementItem{
		item("new", now.Add(-time.Hour)),
		item("week", now.Add(-7*24*time.Hour)),
		item("old", now.Add(-80*24*time.Hour)),
		item("too-old", now.Add(-100*24*time.Hour)),
	}}
	q := &countingQueue{}
	stateFile := filepath.Join(t.TempDir(), "state.json")
	opts := PollerOptions{Interval: time.Hour, Backfill: 90 * 24 * time.Hour, Lookback: 72 * time.Hour, StateFile: stateFile}
	p, err := NewPoller(&fakeAccounts{ids: []string{"accUAH"}}, stmt, q, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	p.PollOnce(context.Background())

	// 90 days need three ranges of at most 31 days + 1 hour
	if len(stmt.calls) != 3 {
		t.Fatalf("backfill made %d statement calls", len(stmt.calls))
	}
	for _, c := range stmt.calls {
		if c.to.Sub(c.from) > MaxStatementRange {
			t.Fatalf("range too long: %v", c)
		}
	}
	if got := stmt.calls[0].from; !got.Equal(now.Add(-90 * 24 * time.Hour)) {
		t.Fatalf("backfill starts at %v", got)
	}
	var ids []string
	for _, e := range q.events {
		ids = append(ids, e.Transaction.ID)
	}
	if len(ids) != 3 || ids[0] != "old" || ids[2] != "new" {
		t.Fatalf("queued %v, want old, week, new in order", ids)
	}
	if q.events[0].ExternalID() != "accUAH:old" {
		t.Fatalf("external id %q", q.events[0].ExternalID())
	}

	// A restarted poller one hour later re-reads only the lookback and skips seen items
	later := now.Add(time.Hour)
	stmt.items = append([]StatementItem{item("fresh", later.Add(-time.Minute))}, stmt.items...)
	stmt.calls = nil
	calls := q.calls
	p2, err := NewPoller(&fakeAccounts{ids: []string{"accUAH"}}, stmt, q, opts)
	if err != nil {
		t.Fatal(err)
	}
	p2.now = func() time.Time { return later }
	p2.PollOnce(context.Background())
	if len(stmt.calls) != 1 || !stmt.calls[0].from.Equal(now.Add(-72*time.Hour)) {
		t.Fatalf("incremental poll calls %v", stmt.calls)
	}
	if q.calls-calls != 1 || q.events[len(q.events)-1].Transaction.ID != "fresh" {
		t.Fatalf("incremental poll enqueued %d items", q.calls-calls)
	}
}

func TestPollerDoesNotAdvanceOnFailure(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	stmt := &fakeStatement{items: []StatementItem{item("a", now.Add(-time.Hour))}}
	q := &countingQueue{}
	q.err = errors.New("disk full")
	opts := PollerOptions{Backfill: 72 * time.Hour, Lookback: 72 * time.Hour, StateFile: filepath.Join(t.TempDir(), "s.json")}
	p, err := NewPoller(&fakeAccounts{ids: []string{"accUAH"}}, stmt, q, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	p.PollOnce(context.Background())
	if !p.state.Accounts["accUAH"].SyncedUntil.IsZero() {
		t.Fatal("state advanced although queueing failed")
	}

	q.err = nil
	p.PollOnce(context.Background())
	if len(q.events) != 1 {
		t.Fatalf("item not queued after recovery: %d", len(q.events))
	}
}

func TestPollerSkipsInvalidItems(t *testing.T) {
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	bad := item("bad", now.Add(-time.Hour))
	bad.CurrencyCode = 0
	stmt := &fakeStatement{items: []StatementItem{bad, item("good", now.Add(-2*time.Hour))}}
	q := &countingQueue{}
	opts := PollerOptions{Lookback: 72 * time.Hour, StateFile: filepath.Join(t.TempDir(), "s.json")}
	p, err := NewPoller(&fakeAccounts{ids: []string{"accUAH"}}, stmt, q, opts)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }
	p.PollOnce(context.Background())
	if len(q.events) != 1 || q.events[0].Transaction.ID != "good" {
		t.Fatalf("queued %d events", len(q.events))
	}
}
