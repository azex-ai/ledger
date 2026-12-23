package postgres_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// Regressions for F5 (2026-12-21 race audit, db-concurrency/report.md):
// once an operator had resolved a deposit_reorgs row, a later detection of
// the same anomaly only bumped last_seen_at on the closed row -- and an
// operator resolving from a view that a concurrent recheck had already
// overtaken closed out an anomaly that was still happening. Either way the
// row left the open queue, service.Onchain stopped rechecking it once the
// booking was outside the recheck window, and I-63's "the anomaly stays
// visible" ended while the anomaly itself had not.

// reorgRowsFor returns every row (open and resolved) for one booking/kind,
// oldest first.
func reorgRowsFor(t *testing.T, pool *pgxpool.Pool, bookingUID, kind string) []core.DepositReorg {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT uid::text, resolved_at, resolution, last_seen_at
		FROM deposit_reorgs WHERE booking_uid = $1::uuid AND kind = $2 ORDER BY id`, bookingUID, kind)
	require.NoError(t, err)
	defer rows.Close()
	var out []core.DepositReorg
	for rows.Next() {
		var r core.DepositReorg
		require.NoError(t, rows.Scan(&r.UID, &r.ResolvedAt, &r.Resolution, &r.LastSeenAt))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func openReorgFor(t *testing.T, store *postgres.DepositReorgStore, bookingUID, kind string) (core.DepositReorg, bool) {
	t.Helper()
	open, err := store.ListOpenReorgs(context.Background(), 1000)
	require.NoError(t, err)
	for _, r := range open {
		if r.BookingUID == bookingUID && r.Kind == kind {
			return r, true
		}
	}
	return core.DepositReorg{}, false
}

// TestDepositReorgStore_RedetectionAfterResolveReopensUnlessHandled: a
// re-detection after close-out opens a NEW row (the operator's resolved row
// and note stay as history) unless the ledger itself shows the anomaly was
// handled -- for a deep reorg, the credited journal fully reversed. That
// exception is what keeps resolve meaningful: after on-call reverses a
// deep-reorged credit the transaction is still off chain, and the recheck
// keeps saying so until the booking leaves its window.
func TestDepositReorgStore_RedetectionAfterResolveReopensUnlessHandled(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	resolveSeen := func(kind, bookingUID, note string) {
		t.Helper()
		r, ok := openReorgFor(t, store, bookingUID, kind)
		require.True(t, ok, "expected an open %s row for %s", kind, bookingUID)
		require.NoError(t, store.ResolveReorg(ctx, kind, bookingUID, note, r.StateVersion))
	}

	t.Run("deep reorg, credit not reversed: reopens", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a01"
		const journal = "0192f000-0000-7000-8000-0000000f5b01" // never posted, so never reversed
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5a", journal))
		resolveSeen(core.ReorgKindDeepReorg, booking, "false alarm: tx back on chain")

		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5a", journal))
		reopened, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok, "the tx left the chain again after the operator closed it as a false alarm; the anomaly must be back on the queue")
		rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
		require.Len(t, rows, 2, "the operator's close-out stays as history; the new episode is its own row")
		assert.False(t, rows[0].IsOpen())
		assert.Equal(t, "false alarm: tx back on chain", rows[0].Resolution)
		assert.Equal(t, reopened.UID, rows[1].UID)

		// The new episode is a normal open row: later detections bump it, not
		// append more.
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5a", journal))
		assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 2)
	})

	t.Run("deep reorg, credit fully reversed: stays closed", func(t *testing.T) {
		f := setupVBFixture(t, pool, ctx)
		ls := postgres.NewLedgerStore(pool)
		credit, err := ls.PostJournal(ctx, f.journalInput(4242, postgrestest.UniqueKey("f5-credit"), decimal.NewFromInt(10)))
		require.NoError(t, err)

		const booking = "0192f000-0000-7000-8000-0000000f5a02"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5b", credit.UID))
		_, err = ls.ReverseJournal(ctx, credit.UID, "deep reorg, RUNBOOK §12")
		require.NoError(t, err)
		resolveSeen(core.ReorgKindDeepReorg, booking, "reversed per RUNBOOK §12")

		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5b", credit.UID))
		_, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		assert.False(t, ok, "the credit is reversed: a tx that is still off chain is the expected end state, not a new anomaly")
		assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 1)
	})

	t.Run("deep reorg, credit only partly reversed: reopens", func(t *testing.T) {
		f := setupVBFixture(t, pool, ctx)
		ls := postgres.NewLedgerStore(pool)
		credit, err := ls.PostJournal(ctx, f.journalInput(4243, postgrestest.UniqueKey("f5-credit-partial"), decimal.NewFromInt(10)))
		require.NoError(t, err)

		const booking = "0192f000-0000-7000-8000-0000000f5a03"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5c", credit.UID))
		_, err = ls.ReverseJournalFraction(ctx, credit.UID, 1, 2, "half", postgrestest.UniqueKey("f5-half"))
		require.NoError(t, err)
		resolveSeen(core.ReorgKindDeepReorg, booking, "reversed half, rest under review")

		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5c", credit.UID))
		_, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		assert.True(t, ok, "half the credit still stands on a tx that is off chain")
	})

	t.Run("shallow reorg failed: reopens", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a04"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindShallowReorgFailed, booking, 1, "0xf5d", ""))
		resolveSeen(core.ReorgKindShallowReorgFailed, booking, "tx gone again, nothing owed")

		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindShallowReorgFailed, booking, 1, "0xf5d", ""))
		_, ok := openReorgFor(t, store, booking, core.ReorgKindShallowReorgFailed)
		assert.True(t, ok)
	})
}

// TestDepositReorgStore_ResolveSucceedsWhenRecheckSawNoChange pins
// review-deposit R-1. The operator lists the queue, a recheck tick observes
// the anomaly again with the SAME conclusion (tx still off chain -- what the
// recheck does to every open deep reorg, every interval), then the operator
// resolves from what they listed. Nothing they decided on has changed, so
// the close-out must go through. The compare-and-set used to be on
// last_seen_at, which every such tick advances, so under normal operation a
// close-out was refused whenever a tick fell between list and resolve.
//
// Falsification: compare ResolveDepositReorg on last_seen_at again (or let
// RecordDepositReorg move state_version).
func TestDepositReorgStore_ResolveSucceedsWhenRecheckSawNoChange(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a21"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr1", ""))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.False(t, listed.TxIncluded, "an episode opens on a miss")

	// Recheck ticks: still off chain.
	for range 3 {
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false))
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr1", ""))
	}
	current, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	assert.True(t, current.LastSeenAt.After(listed.LastSeenAt), "every detection still advances last_seen_at strictly")
	assert.Equal(t, listed.StateVersion, current.StateVersion, "the same conclusion again is not new evidence")

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "reversed per RUNBOOK §12", listed.StateVersion),
		"the recheck saw nothing new; the operator's close-out must go through")
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	assert.False(t, ok)
}

// TestDepositReorgStore_ResolveRefusedWhenTheConclusionFlipped: the operator
// lists the queue, the recheck then records the OPPOSITE conclusion (the tx
// came back on chain), and the operator resolves from what they listed.
// Their decision predates the newest evidence, so the close-out is refused
// with ErrConflict and the row stays open -- they re-list and decide again.
// Resolving with the current state_version succeeds.
func TestDepositReorgStore_ResolveRefusedWhenTheConclusionFlipped(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a11"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5e", ""))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)

	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))

	err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "reversed", listed.StateVersion)
	require.ErrorIs(t, err, core.ErrConflict)
	current, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok, "a refused close-out leaves the anomaly open")
	assert.Equal(t, listed.UID, current.UID)
	assert.True(t, current.TxIncluded)
	assert.NotEqual(t, listed.StateVersion, current.StateVersion, "a flip moves the version")
	assert.False(t, current.StateChangedAt.Before(listed.StateChangedAt))

	// The same conclusion again does not move it a second time.
	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
	again, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	assert.Equal(t, current.StateVersion, again.StateVersion)

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "false alarm: tx back on chain", current.StateVersion))
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	assert.False(t, ok)

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "again", current.StateVersion)
	assert.ErrorIs(t, err, core.ErrNotFound, "nothing open is still ErrNotFound, not ErrConflict")

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "no view", 0)
	assert.ErrorIs(t, err, core.ErrInvalidInput, "a close-out must name the observation state it was decided on")

	// An observation on a booking with nothing open writes nothing.
	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false))
	rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].IsOpen())
}

// TestDepositReorgStore_ResolveWithAnOlderEpisodesVersionNeverClosesANewOne:
// state_version comes from one table-wide sequence, so the version an
// operator copied for an episode that has since been closed (by someone
// else) and reopened cannot close the new episode they never looked at.
func TestDepositReorgStore_ResolveWithAnOlderEpisodesVersionNeverClosesANewOne(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a31"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xep", ""))
	first, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "closed by A", first.StateVersion))

	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xep", ""))
	second, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.NotEqual(t, first.UID, second.UID)
	require.NotEqual(t, first.StateVersion, second.StateVersion)

	err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "closed by B from a stale listing", first.StateVersion)
	require.ErrorIs(t, err, core.ErrConflict)
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	assert.True(t, ok)
}

// TestDepositReorgStore_ConcurrentResolveAndRecheck races an operator's
// resolve against a recheck tick, in the two shapes that matter.
//
// Flip (F5): the row last recorded the tx back on chain, the operator closes
// it as a false alarm from that view, and the recheck concurrently sees the
// tx gone again (observation, then detection -- recheckOpenAnomalies'
// order). Whichever commits first, the anomaly must end up on the open
// queue: recheck first -> the resolve's view is stale and is refused;
// resolve first -> the detection opens a new episode.
//
// No change (R-1): the recheck sees the same conclusion the operator decided
// on. The close-out must succeed in every round, whichever commits first.
func TestDepositReorgStore_ConcurrentResolveAndRecheck(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const rounds = 30
	t.Run("conclusion flips: never swallowed", func(t *testing.T) {
		var refused, reopened int
		for i := range rounds {
			booking := fmt.Sprintf("0192f000-0000-7000-8000-0000000f%04x", 0x5c00+i)
			require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5f", ""))
			require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
			listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
			require.True(t, ok)
			require.True(t, listed.TxIncluded)

			var (
				wg         sync.WaitGroup
				start      = make(chan struct{})
				resolveErr error
				recheckErr error
			)
			wg.Go(func() {
				<-start
				resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "false alarm: tx back on chain", listed.StateVersion)
			})
			wg.Go(func() {
				<-start
				if err := store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false); err != nil {
					recheckErr = err
					return
				}
				recheckErr = store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5f", "")
			})
			close(start)
			wg.Wait()

			require.NoError(t, recheckErr)
			if resolveErr != nil {
				require.ErrorIs(t, resolveErr, core.ErrConflict, "round %d", i)
				refused++
			} else {
				reopened++
			}
			open, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
			require.True(t, ok, "round %d: the tx left the chain again and the anomaly must still be on the open queue (resolve err=%v)", i, resolveErr)
			assert.False(t, open.TxIncluded, "round %d", i)
		}
		t.Logf("rounds=%d recheck-first (resolve refused)=%d resolve-first (new episode opened)=%d", rounds, refused, reopened)
	})

	t.Run("conclusion unchanged: close-out always goes through", func(t *testing.T) {
		var reopened int
		for i := range rounds {
			booking := fmt.Sprintf("0192f000-0000-7000-8000-0000000f%04x", 0x5d00+i)
			require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf60", ""))
			listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
			require.True(t, ok)

			var (
				wg         sync.WaitGroup
				start      = make(chan struct{})
				resolveErr error
				recheckErr error
			)
			wg.Go(func() {
				<-start
				resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "reversed per RUNBOOK §12", listed.StateVersion)
			})
			wg.Go(func() {
				<-start
				if err := store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false); err != nil {
					recheckErr = err
					return
				}
				recheckErr = store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf60", "")
			})
			close(start)
			wg.Wait()

			require.NoError(t, recheckErr)
			require.NoError(t, resolveErr, "round %d: the recheck saw the same conclusion; the close-out must not be refused", i)
			// Resolve-first rounds reopen a new episode (not fully reversed:
			// RecordDepositReorg's reopen rule), which is the documented
			// noise R-3 is about -- not a refusal.
			if _, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg); ok {
				reopened++
			}
		}
		t.Logf("rounds=%d resolve-first (re-detection opened a new episode)=%d", rounds, reopened)
	})
}
