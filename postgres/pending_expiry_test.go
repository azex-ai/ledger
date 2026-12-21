package postgres_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/presets"
)

// pendingExpiryFixture is the minimum the timeout-sweeper regressions below
// share: a migrated database with the pending bundle installed, one
// currency, and the stores the sweeper and its assertions go through.
type pendingExpiryFixture struct {
	pool       *pgxpool.Pool
	ls         *postgres.LedgerStore
	ps         *postgres.PendingStore
	curUID     string
	pendingUID string
}

func newPendingExpiryFixture(t *testing.T, currencyCode string) pendingExpiryFixture {
	t.Helper()
	p := postgrestest.SetupDB(t)
	ctx := context.Background()
	cs := postgres.NewClassificationStore(p)
	ls := postgres.NewLedgerStore(p)
	ts := postgres.NewTemplateStore(p)
	require.NoError(t, presets.InstallPendingBundle(ctx, cs, cs, ts))
	pendingCls, err := cs.GetByCode(ctx, "pending")
	require.NoError(t, err)
	return pendingExpiryFixture{
		pool:       p,
		ls:         ls,
		ps:         postgres.NewPendingStore(p, ls, cs, nil),
		curUID:     postgrestest.SeedCurrency(t, p, currencyCode, "Test "+currencyCode),
		pendingUID: pendingCls.UID,
	}
}

func (f pendingExpiryFixture) add(t *testing.T, holder int64, amount int64, key string) {
	t.Helper()
	_, err := f.ps.AddPending(context.Background(), core.AddPendingInput{
		AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
		IdempotencyKey: postgrestest.UniqueKey(key), Source: "test",
	})
	require.NoError(t, err)
}

func (f pendingExpiryFixture) confirm(t *testing.T, holder int64, amount int64, key string) {
	t.Helper()
	_, err := f.ps.ConfirmPending(context.Background(), core.ConfirmPendingInput{
		AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
		IdempotencyKey: postgrestest.UniqueKey(key), Source: "test",
	})
	require.NoError(t, err)
}

func (f pendingExpiryFixture) pending(t *testing.T, holder int64) decimal.Decimal {
	t.Helper()
	bal, err := f.ls.GetBalance(context.Background(), holder, f.curUID, f.pendingUID)
	require.NoError(t, err)
	return bal
}

// expiryGap separates "old" pending journals from "fresh" ones in the tests
// that need both on one dimension. journals.created_at is append-only
// (migration 018), so the only way to age a journal is to wait; the sweep
// threshold sits in the middle of the gap so neither side is near the cutoff.
const (
	expiryGap       = 1200 * time.Millisecond
	expiryThreshold = 600 * time.Millisecond
)

// TestPendingStore_ExpirePendingOlderThan_SparesFreshDepositWhenOlderOneSettled
// pins F7 (2026-12-21 race audit, db-concurrency/report.md) -- the case the
// audit reproduced. The sweeper used to pick the OLDEST deposit_pending
// journal of a (holder, currency), whether or not it had been settled, and
// decide from the AGGREGATE pending balance. With an old deposit long
// confirmed and a new one still inside its validity window, that aggregate
// is the new deposit's money, and the sweeper cancelled it in the old one's
// name.
//
// Falsification: restore the DISTINCT ON (holder, currency) ... ORDER BY j.id
// ASC selection and the "cancel min(oldest amount, aggregate balance)" rule.
func TestPendingStore_ExpirePendingOlderThan_SparesFreshDepositWhenOlderOneSettled(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-F7A")
	const user int64 = 97004

	f.add(t, user, 100, "f7a-old-add")
	f.confirm(t, user, 100, "f7a-old-confirm")
	time.Sleep(expiryGap)
	f.add(t, user, 100, "f7a-fresh-add")

	cancelled, err := f.ps.ExpirePendingOlderThan(context.Background(), expiryThreshold)
	require.NoError(t, err)
	assert.Zero(t, cancelled, "nothing older than the threshold is still pending")
	bal := f.pending(t, user)
	assert.True(t, bal.Equal(decimal.NewFromInt(100)),
		"the deposit still inside its validity window must not be cancelled; pending left=%s", bal)
}

// TestPendingStore_ExpirePendingOlderThan_PartialSettleCancelsOnlyStaleRemainder
// is the same root cause with a partial confirmation in the middle: 100
// pending long ago, 30 of it confirmed, then a fresh 50. Only the stale 70
// may be released; the fresh 50 stays. The old rule cancelled
// min(100, 120) = 100, eating 30 of the fresh deposit.
func TestPendingStore_ExpirePendingOlderThan_PartialSettleCancelsOnlyStaleRemainder(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-F7B")
	const user int64 = 97005

	f.add(t, user, 100, "f7b-old-add")
	f.confirm(t, user, 30, "f7b-old-confirm")
	time.Sleep(expiryGap)
	f.add(t, user, 50, "f7b-fresh-add")

	cancelled, err := f.ps.ExpirePendingOlderThan(context.Background(), expiryThreshold)
	require.NoError(t, err)
	assert.Equal(t, 1, cancelled)
	bal := f.pending(t, user)
	assert.True(t, bal.Equal(decimal.NewFromInt(50)),
		"only the stale remainder (70) may be cancelled; pending left=%s, want 50", bal)
}

// TestPendingStore_ExpirePendingOlderThan_SweepsSameDimensionAgainAfterFirstExpiry
// pins F7's second half, which the audit only inferred statically: the
// expiry idempotency key was derived from the oldest deposit_pending journal
// of the dimension, and that journal never changes. Once one expiry had been
// posted under it, every later sweep of the same (holder, currency) replayed
// that journal -- reported as a cancellation, moved nothing -- so a later
// deposit that genuinely timed out stayed pending forever.
func TestPendingStore_ExpirePendingOlderThan_SweepsSameDimensionAgainAfterFirstExpiry(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-F7C")
	ctx := context.Background()
	const user int64 = 97006

	f.add(t, user, 100, "f7c-first-add")
	// Negative threshold: cutoff in the future, everything so far is stale.
	cancelled, err := f.ps.ExpirePendingOlderThan(ctx, -time.Second)
	require.NoError(t, err)
	require.Equal(t, 1, cancelled)
	require.True(t, f.pending(t, user).IsZero())

	f.add(t, user, 40, "f7c-second-add")
	cancelled, err = f.ps.ExpirePendingOlderThan(ctx, -time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, cancelled)
	bal := f.pending(t, user)
	assert.True(t, bal.IsZero(),
		"a second deposit that timed out on the same (holder, currency) must be swept too; pending left=%s", bal)

	// And the dimension is now quiet: nothing left to report.
	cancelled, err = f.ps.ExpirePendingOlderThan(ctx, -time.Second)
	require.NoError(t, err)
	assert.Zero(t, cancelled, "a drained dimension must not be reported as expired again")
}

// TestPendingStore_ExpirePendingOlderThan_ConcurrentSweepsCancelOnce runs
// several sweepers over the same stale dimension at once. Exactly one
// cancellation may be posted and reported; the rest must see that the
// dimension moved under them and stand down -- neither a second release
// (impossible anyway: the entries-only gate refuses it) nor a replay counted
// as a fresh expiry, nor an error.
func TestPendingStore_ExpirePendingOlderThan_ConcurrentSweepsCancelOnce(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-F7D")
	ctx := context.Background()
	const user int64 = 97007
	f.add(t, user, 100, "f7d-add")

	const sweepers = 8
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		total int
		errs  []error
		start = make(chan struct{})
	)
	for range sweepers {
		wg.Go(func() {
			<-start
			n, err := f.ps.ExpirePendingOlderThan(ctx, -time.Second)
			mu.Lock()
			defer mu.Unlock()
			total += n
			if err != nil {
				errs = append(errs, err)
			}
		})
	}
	close(start)
	wg.Wait()

	assert.Empty(t, errs)
	assert.Equal(t, 1, total, "one stale deposit, one reported expiry across all sweepers")
	assert.True(t, f.pending(t, user).IsZero())

	var releases int
	require.NoError(t, f.pool.QueryRow(ctx, `
		SELECT count(*) FROM journals j
		JOIN journal_types jt ON jt.id = j.journal_type_id
		WHERE jt.code = 'deposit_release_pending'`).Scan(&releases))
	assert.Equal(t, 1, releases, "exactly one release journal may be posted")
}
