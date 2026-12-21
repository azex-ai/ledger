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
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	resolveSeen := func(kind, bookingUID, note string) {
		t.Helper()
		r, ok := openReorgFor(t, store, bookingUID, kind)
		require.True(t, ok, "expected an open %s row for %s", kind, bookingUID)
		require.NoError(t, store.ResolveReorg(ctx, kind, bookingUID, note, r.LastSeenAt))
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

// TestDepositReorgStore_ResolveRefusesAViewTheRecheckHasOvertaken: the
// operator lists the queue, the recheck observes the anomaly again, then the
// operator resolves from what they listed. Their decision predates the newest
// observation, so the close-out is refused with ErrConflict and the row stays
// open -- they re-list and decide again. Resolving with the current
// last_seen_at succeeds.
func TestDepositReorgStore_ResolveRefusesAViewTheRecheckHasOvertaken(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a11"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5e", ""))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)

	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5e", ""))

	err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "false alarm", listed.LastSeenAt)
	require.ErrorIs(t, err, core.ErrConflict)
	current, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok, "a refused close-out leaves the anomaly open")
	assert.True(t, current.LastSeenAt.After(listed.LastSeenAt), "every detection must advance last_seen_at strictly")

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "false alarm", current.LastSeenAt))
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	assert.False(t, ok)

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "again", current.LastSeenAt)
	assert.ErrorIs(t, err, core.ErrNotFound, "nothing open is still ErrNotFound, not ErrConflict")

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "no view", time.Time{})
	assert.ErrorIs(t, err, core.ErrInvalidInput, "a close-out must name the observation it was decided on")
}

// TestDepositReorgStore_ConcurrentResolveAndRecheckNeverSwallowsAnomaly
// races an operator's resolve against a recheck tick that observes the same
// (unreversed) anomaly again. Whichever commits first, the anomaly must end
// up on the open queue: recheck first -> the resolve's view is stale and is
// refused; resolve first -> the detection opens a new row.
func TestDepositReorgStore_ConcurrentResolveAndRecheckNeverSwallowsAnomaly(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const rounds = 30
	var refused, reopened int
	for i := range rounds {
		booking := fmt.Sprintf("0192f000-0000-7000-8000-0000000f%04x", 0x5c00+i)
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5f", ""))
		listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok)

		var (
			wg         sync.WaitGroup
			start      = make(chan struct{})
			resolveErr error
			recordErr  error
		)
		wg.Go(func() {
			<-start
			resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, "false alarm", listed.LastSeenAt)
		})
		wg.Go(func() {
			<-start
			recordErr = store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5f", "")
		})
		close(start)
		wg.Wait()

		require.NoError(t, recordErr)
		if resolveErr != nil {
			require.ErrorIs(t, resolveErr, core.ErrConflict, "round %d", i)
			refused++
		} else {
			reopened++
		}
		_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok, "round %d: the anomaly was observed again and must still be on the open queue (resolve err=%v)", i, resolveErr)
	}
	// Which side won is up to the scheduler; both outcomes are asserted
	// above. Logged so a run shows which orderings it actually exercised.
	t.Logf("rounds=%d recheck-first (resolve refused)=%d resolve-first (new episode opened)=%d", rounds, refused, reopened)
}
