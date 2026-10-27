package mono

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/rs/zerolog/log"
)

// AccountSource lists the Monobank accounts that have a destination
type AccountSource interface {
	MappedBankAccounts(ctx context.Context) ([]string, error)
}

// StatementSource reads account statements
type StatementSource interface {
	Statement(ctx context.Context, account string, from, to time.Time) ([]StatementItem, error)
}

// PollerOptions control the statement poller; zero values select defaults
type PollerOptions struct {
	// Interval between polls
	Interval time.Duration
	// Backfill is how far back the first poll of an account reaches
	Backfill time.Duration
	// Lookback is re-read before the end of the previous poll on every poll,
	// to catch items Monobank publishes late
	Lookback time.Duration
	// StateFile keeps per-account progress and recently queued item ids
	StateFile string
}

// Poller periodically reads the statements of mapped accounts and queues
// items that were not queued before. It complements the webhook: events lost
// while the service or the webhook was down are recovered, and the first poll
// imports history. Delivery stays idempotent, so items also received by the
// webhook are harmless duplicates.
type Poller struct {
	accounts  AccountSource
	statement StatementSource
	queue     Enqueuer
	opts      PollerOptions
	now       func() time.Time

	state pollerState
}

type pollerState struct {
	Accounts map[string]*accountPollState `json:"accounts"`
}

type accountPollState struct {
	// SyncedUntil is the end of the last fully queued statement range
	SyncedUntil time.Time `json:"synced_until"`
	// Seen maps queued item ids to their unix time, pruned past the lookback
	Seen map[string]int64 `json:"seen"`
}

// NewPoller loads the poller state from opts.StateFile
func NewPoller(accounts AccountSource, statement StatementSource, q Enqueuer, opts PollerOptions) (*Poller, error) {
	if opts.Interval <= 0 {
		opts.Interval = time.Hour
	}
	if opts.Lookback <= 0 {
		opts.Lookback = 72 * time.Hour
	}
	if opts.Backfill < opts.Lookback {
		opts.Backfill = opts.Lookback
	}
	p := &Poller{
		accounts:  accounts,
		statement: statement,
		queue:     q,
		opts:      opts,
		now:       time.Now,
		state:     pollerState{Accounts: map[string]*accountPollState{}},
	}
	b, err := os.ReadFile(opts.StateFile)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("read poller state: %w", err)
	default:
		if err := json.Unmarshal(b, &p.state); err != nil {
			// Losing the state only causes a re-read; delivery is idempotent
			log.Error().Err(err).Msg("Corrupted poller state, starting over")
			p.state = pollerState{}
		}
		if p.state.Accounts == nil {
			p.state.Accounts = map[string]*accountPollState{}
		}
	}
	return p, nil
}

// Run polls immediately and then every Interval until ctx is cancelled
func (p *Poller) Run(ctx context.Context) {
	log.Info().Dur("interval", p.opts.Interval).Msg("Monobank statement polling started")
	for {
		p.PollOnce(ctx)
		t := time.NewTimer(p.opts.Interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// PollOnce syncs every mapped account once
func (p *Poller) PollOnce(ctx context.Context) {
	ids, err := p.accounts.MappedBankAccounts(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.Error().Err(err).Msg("Statement poll skipped: cannot list mapped accounts")
		}
		return
	}
	for _, id := range ids {
		if err := p.syncAccount(ctx, id); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Error().Err(err).Str("monobank_account", id).Msg("Statement poll failed, will retry on the next poll")
		}
	}
}

func (p *Poller) syncAccount(ctx context.Context, account string) error {
	st := p.state.Accounts[account]
	if st == nil {
		st = &accountPollState{}
		p.state.Accounts[account] = st
	}
	if st.Seen == nil {
		st.Seen = map[string]int64{}
	}
	logger := log.With().Str("monobank_account", account).Logger()

	now := p.now()
	from := st.SyncedUntil.Add(-p.opts.Lookback)
	if st.SyncedUntil.IsZero() {
		from = now.Add(-p.opts.Backfill)
		logger.Info().Time("from", from).Msg("Importing statement history")
	}
	queued := 0
	defer func() {
		if queued > 0 {
			logger.Info().Int("queued", queued).Msg("Statement items queued")
		}
	}()
	// Oldest range first, so SyncedUntil only advances over fully queued ranges
	for chunkFrom := from; chunkFrom.Before(now); {
		chunkTo := chunkFrom.Add(MaxStatementRange)
		if chunkTo.After(now) {
			chunkTo = now
		}
		items, err := p.statement.Statement(ctx, account, chunkFrom, chunkTo)
		if err != nil {
			return err
		}
		// Statement items are newest first; queue in chronological order
		for i := len(items) - 1; i >= 0; i-- {
			si := &items[i]
			if _, ok := st.Seen[si.ID]; ok {
				continue
			}
			if err := validateStatementItem(account, si, now); err != nil {
				logger.Warn().Err(err).Str("transaction_id", truncateLog(si.ID)).Msg("Skipping invalid statement item")
				continue
			}
			if _, err := p.queue.Enqueue(statementItemToDTO(account, si)); err != nil {
				return errors.Join(fmt.Errorf("queue statement item: %w", err), p.save())
			}
			st.Seen[si.ID] = si.Time
			queued++
		}
		if chunkTo.After(st.SyncedUntil) {
			st.SyncedUntil = chunkTo
		}
		p.prune(st)
		if err := p.save(); err != nil {
			return err
		}
		chunkFrom = chunkTo
	}
	return nil
}

// prune forgets items older than any range the next poll will read
func (p *Poller) prune(st *accountPollState) {
	cutoff := st.SyncedUntil.Add(-p.opts.Lookback - 24*time.Hour).Unix()
	for id, t := range st.Seen {
		if t < cutoff {
			delete(st.Seen, id)
		}
	}
}

// save atomically writes the state: temp file, fsync, rename
func (p *Poller) save() error {
	b, err := json.Marshal(p.state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p.opts.StateFile)
	f, err := os.CreateTemp(dir, filepath.Base(p.opts.StateFile)+".*.tmp")
	if err != nil {
		return fmt.Errorf("poller state write: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if _, err := f.Write(b); err != nil {
		f.Close()
		return fmt.Errorf("poller state write: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("poller state sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("poller state close: %w", err)
	}
	if err := os.Rename(tmp, p.opts.StateFile); err != nil {
		return fmt.Errorf("poller state rename: %w", err)
	}
	return nil
}
