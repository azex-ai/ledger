package postgres_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// releaseJournals returns, oldest first, the metadata of every
// deposit_release_pending journal posted to holder's pending dimension by
// the timeout sweeper.
func (f pendingExpiryFixture) releaseJournals(t *testing.T, holder int64) []map[string]string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT j.metadata
		FROM journals j
		JOIN journal_types jt ON jt.id = j.journal_type_id
		WHERE jt.code = 'deposit_release_pending'
		  AND j.source = 'pending_timeout_sweeper'
		  AND EXISTS (SELECT 1 FROM journal_entries je WHERE je.journal_id = j.id AND je.account_holder = $1)
		ORDER BY j.id`, holder)
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]string
	for rows.Next() {
		var m map[string]string
		require.NoError(t, rows.Scan(&m))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestPendingStore_ExpirePendingOlderThan_FrequentDepositorOldStuckDepositReleased
// is review-deposit R-2's root fix. A deposit of 100 never confirms; the
// same holder then deposits 50 three times, each in a later window, and each
// is confirmed -- naming the deposit it settles. A fresh 30 is still in
// flight when the sweep runs.
//
// Under the fungible rule (every confirm charged to the oldest credit) the
// stuck 100 was never stale -- stale = 130 - 80 (fresh) < 100 here, and with
// enough traffic always <= 0 -- so it sat in pending for good. Now each
// confirm settles its own deposit, the stuck one keeps its full 100 open, and
// the sweep releases exactly it: 100, named to its deposit journal, once. The
// fresh 30 stays, and so does nothing else.
//
// Falsification: drop the 'pending_journal_uid' branch from
// ledger_pending_lots (migration 037), or stop ConfirmPending recording it:
// the sweep releases 50 (the unnamed rule's stale amount) or nothing.
func TestPendingStore_ExpirePendingOlderThan_FrequentDepositorOldStuckDepositReleased(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-R2A")
	rec := &blockedGaugeRecorder{}
	ps := f.ps.WithMetrics(rec)
	const user int64 = 97200

	stuck := f.add(t, user, 100, "r2a-stuck") // never confirms
	for round := range 2 {
		d := f.add(t, user, 50, fmt.Sprintf("r2a-old-%d", round))
		f.confirmNamed(t, user, 50, d.UID, fmt.Sprintf("r2a-old-confirm-%d", round))
	}
	cutoff := f.mark(t)
	d := f.add(t, user, 50, "r2a-fresh-confirmed")
	f.confirmNamed(t, user, 50, d.UID, "r2a-fresh-confirm")
	f.add(t, user, 30, "r2a-fresh-inflight")
	require.True(t, f.pending(t, user).Equal(decimal.NewFromInt(130)))

	released, err := postgres.ExpirePendingBeforeForTest(context.Background(), ps, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, released, "exactly the stuck deposit is released")
	assert.True(t, f.pending(t, user).Equal(decimal.NewFromInt(30)),
		"the stuck 100 leaves, the fresh 30 stays; pending=%s", f.pending(t, user))
	rels := f.releaseJournals(t, user)
	require.Len(t, rels, 1)
	assert.Equal(t, stuck.UID, rels[0][core.PendingJournalUIDKey], "the release names the deposit it expires")
	assert.Equal(t, int64(0), rec.last(t), "nothing is blocked once confirms name their deposit")

	// Replay: the same sweep again posts nothing.
	released2, err := postgres.ExpirePendingBeforeForTest(context.Background(), ps, cutoff)
	require.NoError(t, err)
	assert.Zero(t, released2)
	assert.Len(t, f.releaseJournals(t, user), 1)
	assert.True(t, f.pending(t, user).Equal(decimal.NewFromInt(30)))
}

// TestPendingStore_ExpirePendingOlderThan_ReleasesEachTimedOutDepositOfADimension:
// two old deposits on one dimension never confirm, a third old one is
// confirmed by name, and a fresh one is in flight. Each timed-out deposit is
// released by its own journal, named to it, for its own amount.
func TestPendingStore_ExpirePendingOlderThan_ReleasesEachTimedOutDepositOfADimension(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-R2B")
	const user int64 = 97201

	a := f.add(t, user, 70, "r2b-a")
	b := f.add(t, user, 20, "r2b-b")
	c := f.add(t, user, 40, "r2b-c")
	f.confirmNamed(t, user, 15, c.UID, "r2b-c-confirm-part") // 25 of c stays open
	cutoff := f.mark(t)
	f.add(t, user, 5, "r2b-fresh")

	released3, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 3, released3)
	assert.True(t, f.pending(t, user).Equal(decimal.NewFromInt(5)), "pending=%s", f.pending(t, user))
	rels := f.releaseJournals(t, user)
	require.Len(t, rels, 3)
	assert.Equal(t, []string{a.UID, b.UID, c.UID},
		[]string{rels[0][core.PendingJournalUIDKey], rels[1][core.PendingJournalUIDKey], rels[2][core.PendingJournalUIDKey]},
		"oldest first, one release per deposit")
}

// TestPendingStore_ExpirePendingOlderThan_ReversedFreshDepositDoesNotHideAnOldOne:
// reversing a deposit drains THAT deposit (reversal_of names it), so a fresh
// deposit reversed inside the window no longer counts as a drain of the old,
// stuck one.
func TestPendingStore_ExpirePendingOlderThan_ReversedFreshDepositDoesNotHideAnOldOne(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-R2C")
	ctx := context.Background()
	const user int64 = 97202

	f.add(t, user, 100, "r2c-stuck")
	cutoff := f.mark(t)
	fresh := f.add(t, user, 100, "r2c-fresh")
	_, err := f.ls.ReverseJournal(ctx, fresh.UID, "deposit turned out invalid")
	require.NoError(t, err)

	released4, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 1, released4)
	assert.True(t, f.pending(t, user).IsZero(), "pending=%s", f.pending(t, user))
}

// TestPendingStore_NamedConfirmAndCancel_AreCheckedAgainstTheirDeposit pins
// what naming a deposit commits the caller to, under the balance lock:
//
//   - a named drain may take at most what is left of THAT deposit, even when
//     the dimension holds more (ErrInsufficientBalance);
//   - the name must be a deposit_pending journal of the same holder and
//     currency (ErrInvalidInput) -- not another holder's deposit, not a
//     confirm journal, not a malformed uid;
//   - the reserved metadata key cannot be smuggled in through Metadata;
//   - idempotency covers the name: same key + same name replays, same key +
//     another name is ErrConflict;
//   - a deposit the sweeper expired cannot be confirmed late by name, even
//     though a fresh deposit keeps the dimension's balance up (the late
//     confirm would otherwise mint the fresh deposit's money in the expired
//     one's name).
func TestPendingStore_NamedConfirmAndCancel_AreCheckedAgainstTheirDeposit(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-R2D")
	ctx := context.Background()
	const user, other int64 = 97203, 97204

	a := f.add(t, user, 40, "r2d-a")
	b := f.add(t, user, 60, "r2d-b")
	otherDep := f.add(t, other, 10, "r2d-other")

	confirm := func(depositUID string, amount int64, key string) (*core.Journal, error) {
		return f.ps.ConfirmPending(ctx, core.ConfirmPendingInput{
			AccountHolder: user, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
			PendingJournalUID: depositUID, IdempotencyKey: key, Source: "test",
		})
	}
	cancel := func(depositUID string, amount int64, key string) (*core.Journal, error) {
		return f.ps.CancelPending(ctx, core.CancelPendingInput{
			AccountHolder: user, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(amount),
			PendingJournalUID: depositUID, IdempotencyKey: key, Source: "test",
		})
	}

	_, err := confirm(a.UID, 41, postgrestest.UniqueKey("r2d-over"))
	require.ErrorIs(t, err, core.ErrInsufficientBalance, "a's 40 bounds a named confirm although the dimension holds 100")
	_, err = cancel(a.UID, 41, postgrestest.UniqueKey("r2d-over-cancel"))
	require.ErrorIs(t, err, core.ErrInsufficientBalance)

	_, err = confirm(otherDep.UID, 5, postgrestest.UniqueKey("r2d-foreign"))
	require.ErrorIs(t, err, core.ErrInvalidInput, "another holder's deposit")
	_, err = confirm("not-a-uid", 5, postgrestest.UniqueKey("r2d-malformed"))
	require.ErrorIs(t, err, core.ErrInvalidInput)

	key := postgrestest.UniqueKey("r2d-a-confirm")
	first, err := confirm(a.UID, 25, key)
	require.NoError(t, err)
	assert.Equal(t, a.UID, first.Metadata[core.PendingJournalUIDKey])
	_, err = confirm(first.UID, 1, postgrestest.UniqueKey("r2d-not-a-deposit"))
	require.ErrorIs(t, err, core.ErrInvalidInput, "a confirm journal is not a deposit")

	replay, err := confirm(a.UID, 25, key)
	require.NoError(t, err)
	assert.Equal(t, first.UID, replay.UID, "same key, same deposit: the original journal")
	_, err = confirm(b.UID, 25, key)
	require.ErrorIs(t, err, core.ErrConflict, "same key, another deposit")
	_, err = confirm("", 25, key)
	require.ErrorIs(t, err, core.ErrConflict, "same key, deposit no longer named")

	_, err = confirm(a.UID, 16, postgrestest.UniqueKey("r2d-a-rest"))
	require.ErrorIs(t, err, core.ErrInsufficientBalance, "only 15 of a is left")

	_, err = f.ps.ConfirmPending(ctx, core.ConfirmPendingInput{
		AccountHolder: user, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(1),
		Metadata:       map[string]string{core.PendingJournalUIDKey: b.UID},
		IdempotencyKey: postgrestest.UniqueKey("r2d-smuggled"), Source: "test",
	})
	require.ErrorIs(t, err, core.ErrInvalidInput, "the key is set from PendingJournalUID only")

	// Expire a (15 left) and b (60) -- and the other holder's 10 -- with
	// everything so far old, then deposit fresh money: a late named confirm
	// of b is refused.
	cutoff := f.mark(t)
	f.add(t, user, 100, "r2d-fresh")
	released5, err := postgres.ExpirePendingBeforeForTest(context.Background(), f.ps, cutoff)
	require.NoError(t, err)
	assert.Equal(t, 3, released5, "a's 15, b's 60, and the other holder's untouched 10")
	require.True(t, f.pending(t, user).Equal(decimal.NewFromInt(100)))
	_, err = confirm(b.UID, 60, postgrestest.UniqueKey("r2d-late"))
	require.ErrorIs(t, err, core.ErrInsufficientBalance, "b was expired; its late confirm must not take the fresh deposit's money")
	assert.True(t, f.pending(t, user).Equal(decimal.NewFromInt(100)))
}

// TestPendingStore_ExpirePendingOlderThan_NeverReleasesFreshMoney_Property
// drives random histories through the real store and checks two properties
// after a sweep at a cutoff read between the "old" and the "fresh" half:
//
//  1. safety, always: every fresh deposit keeps what is truly left of it --
//     pending after the sweep >= sum over fresh deposits of (amount - what
//     was really drained from it), whatever mix of named and unnamed drains
//     the history used;
//  2. liveness, when every drain named its deposit: pending after the sweep
//     == exactly that sum -- every old deposit's remainder was released.
//
// The test knows which deposit each drain "really" settled; an unnamed drain
// hides that from the ledger, which is why (2) is only claimed for histories
// in which all drains are named. Seeded; the seed is logged.
func TestPendingStore_ExpirePendingOlderThan_NeverReleasesFreshMoney_Property(t *testing.T) {
	f := newPendingExpiryFixture(t, "USDT-R2P")
	ctx := context.Background()
	seed := uint64(20261222)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	t.Logf("seed=%d", seed)

	type deposit struct {
		uid  string
		left int64
	}
	const cases = 24
	for c := range cases {
		holder := int64(97300 + c)
		allNamed := c%2 == 0
		var oldDeps, freshDeps []*deposit

		drainSome := func(deps []*deposit, tag string) {
			for i, d := range deps {
				if d.left == 0 || r.IntN(3) == 0 {
					continue
				}
				amt := 1 + r.IntN(int(d.left))
				name := d.uid
				if !allNamed && r.IntN(2) == 0 {
					name = ""
				}
				key := postgrestest.UniqueKey(fmt.Sprintf("r2p-%d-%s-%d", c, tag, i))
				var err error
				if r.IntN(2) == 0 {
					_, err = f.ps.ConfirmPending(ctx, core.ConfirmPendingInput{
						AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(int64(amt)),
						PendingJournalUID: name, IdempotencyKey: key, Source: "test",
					})
				} else {
					_, err = f.ps.CancelPending(ctx, core.CancelPendingInput{
						AccountHolder: holder, CurrencyUID: f.curUID, Amount: decimal.NewFromInt(int64(amt)),
						PendingJournalUID: name, IdempotencyKey: key, Source: "test",
					})
				}
				require.NoError(t, err, "case %d", c)
				d.left -= int64(amt)
			}
		}

		for i := range 1 + r.IntN(4) {
			amt := int64(1 + r.IntN(100))
			j := f.add(t, holder, amt, fmt.Sprintf("r2p-%d-old-%d", c, i))
			oldDeps = append(oldDeps, &deposit{uid: j.UID, left: amt})
		}
		drainSome(oldDeps, "old-drain")
		cutoff := f.mark(t)
		for i := range 1 + r.IntN(4) {
			amt := int64(1 + r.IntN(100))
			j := f.add(t, holder, amt, fmt.Sprintf("r2p-%d-fresh-%d", c, i))
			freshDeps = append(freshDeps, &deposit{uid: j.UID, left: amt})
		}
		// Drains inside the window, of old and fresh deposits alike -- the
		// shape that used to hide old deposits.
		drainSome(append(append([]*deposit{}, oldDeps...), freshDeps...), "window-drain")

		var freshLeft int64
		for _, d := range freshDeps {
			freshLeft += d.left
		}
		before := f.pending(t, holder)
		_, err := postgres.ExpirePendingBeforeForTest(ctx, f.ps, cutoff)
		require.NoError(t, err)
		after := f.pending(t, holder)

		assert.True(t, after.GreaterThanOrEqual(decimal.NewFromInt(freshLeft)),
			"case %d (allNamed=%v): fresh money released: before=%s after=%s fresh left=%d", c, allNamed, before, after, freshLeft)
		if allNamed {
			assert.True(t, after.Equal(decimal.NewFromInt(freshLeft)),
				"case %d: every old remainder must be released when drains name their deposit: before=%s after=%s fresh left=%d", c, before, after, freshLeft)
		}
	}
}
