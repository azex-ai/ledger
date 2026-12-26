package postgres_test

import (
	"context"
	"fmt"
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

func (f pendingExpiryFixture) add(t *testing.T, holder int64, amount int64, key string) *core.Journal {
	t.Helper()
	j, err := f.ps.AddPending(context.Background(), core.AddPendingInput{
		AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
		IdempotencyKey: postgrestest.UniqueKey(key), Source: "test",
	})
	require.NoError(t, err)
	return j
}

func (f pendingExpiryFixture) confirm(t *testing.T, holder int64, amount int64, key string) {
	t.Helper()
	f.confirmNamed(t, holder, amount, "", key)
}

// confirmNamed confirms amount of the deposit whose deposit_pending journal
// is depositUID ("" = not named, the pre-2026-12-22 call shape).
func (f pendingExpiryFixture) confirmNamed(t *testing.T, holder int64, amount int64, depositUID, key string) {
	t.Helper()
	_, err := f.ps.ConfirmPending(context.Background(), core.ConfirmPendingInput{
		AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
		PendingJournalUID: depositUID,
		IdempotencyKey:    postgrestest.UniqueKey(key), Source: "test",
	})
	require.NoError(t, err)
}

func (f pendingExpiryFixture) pending(t *testing.T, holder int64) decimal.Decimal {
	t.Helper()
	bal, err := f.ls.GetBalance(context.Background(), holder, f.curUID, f.pendingUID)
	require.NoError(t, err)
	return bal
}

// mark reads the DATABASE clock -- the clock journals.created_at and the
// sweeper's cutoff are on. Every journal committed before mark returns was
// created strictly before it (its transaction started earlier); every
// journal posted after mark returns is created at or after it. Used as the
// sweep cutoff, it splits "old" from "fresh" by the order of the writes, not
// by wall-clock time: the tests used to sleep 1.2s and sweep with a 600ms
// threshold, and a loaded shared PostgreSQL taking >600ms over the "fresh"
// writes turned them old and failed the run.
func (f pendingExpiryFixture) mark(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, f.pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now))
	return now
}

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
	cutoff := f.mark(t)
	f.add(t, user, 100, "f7a-fresh-add")

	cancelled, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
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
	cutoff := f.mark(t)
	f.add(t, user, 50, "f7b-fresh-add")

	cancelled, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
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

// blockedGaugeRecorder captures core.Metrics.PendingExpiryBlocked readings.
type blockedGaugeRecorder struct {
	core.NoopMetrics
	mu       sync.Mutex
	readings []int64
}

func (r *blockedGaugeRecorder) PendingExpiryBlocked(count int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readings = append(r.readings, count)
}

func (r *blockedGaugeRecorder) last(t *testing.T) int64 {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.readings, "the sweeper must sample the blocked gauge on every call")
	return r.readings[len(r.readings)-1]
}

// TestPendingStore_ExpirePendingOlderThan_ActiveDepositorBlocksAnOldPending
// pins I-72's liveness limit (review-deposit R-2) as what it is: a known
// limit, made visible. An old deposit never confirms; the same holder then
// deposits 100 again and that deposit confirms within the threshold.
// Pending is fungible, so the sweeper charges the fresh confirmation to the
// oldest credit -- stale = balance 100 - fresh increase 100 = 0 -- and
// releases nothing, although the old 100 is stuck. (Real traffic: a holder
// whose deposits inside any threshold-long window add up to at least the
// stuck amount.) What must hold:
//
//   - the sweeper still releases nothing it cannot prove stale (no fresh
//     money touched);
//   - the dimension is counted by core.Metrics.PendingExpiryBlocked and
//     listed by ListPendingExpiryBlocked, with the stuck bound;
//   - a dimension whose old deposit confirmed BEFORE the cutoff is not
//     listed (no false alarm for an ordinary active depositor);
//   - the RUNBOOK remedy (an operator's CancelPending) clears it.
//
// Falsification: drop the blocked sample from ExpirePendingOlderThan, or the
// held_at_cutoff > 0 condition from ListPendingExpiryBlocked (the control
// dimension then shows up).
func TestPendingStore_ExpirePendingOlderThan_ActiveDepositorBlocksAnOldPending(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-F7E")
	ctx := context.Background()
	rec := &blockedGaugeRecorder{}
	ps := f.ps.WithMetrics(rec)
	const stuck, control int64 = 97008, 97009

	f.add(t, stuck, 100, "f7e-stuck-old-add") // never confirms
	f.add(t, control, 100, "f7e-control-old-add")
	f.confirm(t, control, 100, "f7e-control-old-confirm") // confirmed before the cutoff
	cutoff := f.mark(t)
	f.add(t, stuck, 100, "f7e-stuck-fresh-add")
	f.confirm(t, stuck, 100, "f7e-stuck-fresh-confirm") // the active depositor's next deposit
	f.add(t, control, 40, "f7e-control-fresh-add")      // ordinary fresh pending

	cancelled, err := postgres.ExpirePendingBeforeForTest(context.Background(), ps, cutoff)
	require.NoError(t, err)
	assert.Zero(t, cancelled, "known limit: the stuck 100 is not provably stale, so nothing is released")
	assert.True(t, f.pending(t, stuck).Equal(decimal.NewFromInt(100)))
	assert.True(t, f.pending(t, control).Equal(decimal.NewFromInt(40)), "fresh money is never released")
	assert.Equal(t, int64(1), rec.last(t), "the stuck dimension -- and only it -- is counted")

	blocked, err := postgres.ListPendingExpiryBlockedBeforeForTest(ctx, ps, cutoff)
	require.NoError(t, err)
	require.Len(t, blocked, 1)
	assert.Equal(t, stuck, blocked[0].AccountHolder)
	assert.Equal(t, f.curUID, blocked[0].CurrencyUID)
	assert.True(t, blocked[0].Balance.Equal(decimal.NewFromInt(100)), "balance=%s", blocked[0].Balance)
	assert.True(t, blocked[0].HeldAtCutoff.Equal(decimal.NewFromInt(100)), "held_at_cutoff=%s", blocked[0].HeldAtCutoff)

	// RUNBOOK remedy: the operator confirms which deposit is stuck and
	// cancels it by hand.
	_, err = f.ps.CancelPending(ctx, core.CancelPendingInput{
		AccountHolder: stuck, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(100),
		Reason: "stuck pending, verified never arrived", IdempotencyKey: postgrestest.UniqueKey("f7e-operator-cancel"), Source: "operator",
	})
	require.NoError(t, err)
	_, err = postgres.ExpirePendingBeforeForTest(context.Background(), ps, cutoff)
	require.NoError(t, err)
	assert.Zero(t, rec.last(t), "cleared once the operator released it")
	blocked, err = postgres.ListPendingExpiryBlockedBeforeForTest(ctx, ps, cutoff)
	require.NoError(t, err)
	assert.Empty(t, blocked)
}

// TestPendingStore_ExpirePendingOlderThan_RacesConfirmAndFreshDeposit races
// the sweeper against the two writes that share its dimension (review-deposit
// R-7a): a ConfirmPending for the stale deposit and a fresh AddPending, on
// several holders at once, with three sweepers. On every holder the stale
// 100 must leave pending exactly once -- released by a sweeper or confirmed,
// never both, never neither -- and the fresh 30 must never be released.
// Whichever side loses fails cleanly: the confirm with
// ErrInsufficientBalance, a sweeper by standing down.
//
// Run twice: with the confirm naming the deposit it settles (the per-deposit
// path, I-72) and without (the fungible path every pre-2026-12-22 caller is
// on). The cutoff is read from the database clock after the old deposits and
// before the race, so the fresh 30 is fresh by construction however long the
// race takes on a loaded server.
func TestPendingStore_ExpirePendingOlderThan_RacesConfirmAndFreshDeposit(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run(fmt.Sprintf("named=%v", named), func(t *testing.T) {
			f := newPendingExpiryFixture(t, fmt.Sprintf("USDT-F7F-%v", named))
			ctx := context.Background()
			const holders = 12
			holderOf := func(i int) int64 { return 97100 + int64(i) }
			var deposits [holders]string
			for i := range holders {
				deposits[i] = f.add(t, holderOf(i), 100, fmt.Sprintf("f7f-old-%d", i)).UID
			}
			cutoff := f.mark(t)

			var (
				wg          sync.WaitGroup
				start       = make(chan struct{})
				sweepErrs   [3]error
				confirmErrs [holders]error
				addErrs     [holders]error
			)
			for k := range sweepErrs {
				wg.Go(func() {
					<-start
					_, sweepErrs[k] = postgres.ExpirePendingBeforeForTest(ctx, f.ps, cutoff)
				})
			}
			for i := range holders {
				wg.Go(func() {
					<-start
					// Staggered only so both orders occur (an undelayed
					// confirm nearly always beats a sweeper's candidate
					// query); correctness does not depend on it.
					time.Sleep(time.Duration(i%4) * 50 * time.Millisecond)
					in := core.ConfirmPendingInput{
						AccountHolder: holderOf(i), CurrencyUID: f.curUID, Amount: decimal.NewFromInt(100),
						IdempotencyKey: postgrestest.UniqueKey(fmt.Sprintf("f7f-confirm-%d", i)), Source: "test",
					}
					if named {
						in.PendingJournalUID = deposits[i]
					}
					_, confirmErrs[i] = f.ps.ConfirmPending(ctx, in)
				})
				wg.Go(func() {
					<-start
					_, addErrs[i] = f.ps.AddPending(ctx, core.AddPendingInput{
						AccountHolder: holderOf(i), CurrencyUID: f.curUID, Amount: decimal.NewFromInt(30),
						IdempotencyKey: postgrestest.UniqueKey(fmt.Sprintf("f7f-fresh-%d", i)), Source: "test",
					})
				})
			}
			close(start)
			wg.Wait()

			for _, err := range sweepErrs {
				require.NoError(t, err)
			}
			// A sweeper that lost every race on some holder leaves it to the
			// next call: run one more, uncontended, before judging the end
			// state.
			_, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
			require.NoError(t, err)

			var sweptFirst, confirmedFirst int
			for i := range holders {
				require.NoError(t, addErrs[i], "holder %d", i)
				if confirmErrs[i] != nil {
					require.ErrorIs(t, confirmErrs[i], core.ErrInsufficientBalance, "holder %d", i)
					sweptFirst++
				} else {
					confirmedFirst++
				}
				bal := f.pending(t, holderOf(i))
				assert.True(t, bal.Equal(decimal.NewFromInt(30)),
					"holder %d: the stale 100 leaves exactly once and the fresh 30 stays; pending=%s (confirm err=%v)", i, bal, confirmErrs[i])
			}
			t.Logf("named=%v holders=%d sweeper-first=%d confirm-first=%d", named, holders, sweptFirst, confirmedFirst)
		})
	}
}
