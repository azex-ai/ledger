package postgres_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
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

// observeOffChainAgain is one recheck tick that finds the tx still off
// chain, in recheckOpenAnomalies' / handleReorg's order: the observation,
// then the detection.
func observeOffChainAgain(t *testing.T, store *postgres.DepositReorgStore, kind, booking, txHash, journal string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.RecordReorgObservation(ctx, kind, booking, false))
	require.NoError(t, store.RecordReorg(ctx, kind, booking, 1, txHash, journal))
}

// TestDepositReorgStore_ResolvedConclusionUnchangedDoesNotReopen pins
// review-deposit R-3. An operator closes out an anomaly while its tx is off
// chain, and the recheck keeps observing exactly that -- what it does every
// tick until the booking leaves its window. Nothing contradicts the
// close-out, so nothing reopens, whatever the operator did about it: the
// reopen rule is about the observation (the resolved row's frozen
// tx_included), not about the ledger. Before migration 038 only a fully
// reversed credit stayed closed; an accepted loss, a judged false positive
// or a partial reversal reopened on every tick.
//
// Falsification: make RecordDepositReorg open a row whenever nothing is
// open (the pre-035 shape of "a detection is an episode"), or make
// ReopenDepositReorg ignore tx_included.
func TestDepositReorgStore_ResolvedConclusionUnchangedDoesNotReopen(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	closeOut := func(kind, booking string, d core.ReorgDisposition, note string) {
		t.Helper()
		r, ok := openReorgFor(t, store, booking, kind)
		require.True(t, ok, "expected an open %s row for %s", kind, booking)
		require.False(t, r.TxIncluded)
		require.NoError(t, store.ResolveReorg(ctx, kind, booking, d, note, r.StateVersion))
	}
	assertStaysClosed := func(kind, booking string) {
		t.Helper()
		_, ok := openReorgFor(t, store, booking, kind)
		assert.False(t, ok, "the tx is still off chain, exactly what the close-out was decided on: nothing to reopen")
		rows := reorgRowsFor(t, pool, booking, kind)
		assert.Len(t, rows, 1, "no new episode")
	}

	t.Run("deep reorg, accepted loss (credit not reversed)", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a01"
		const journal = "0192f000-0000-7000-8000-0000000f5b01" // never posted, so never reversed
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5a", journal))
		closeOut(core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "holder already withdrew; written off")
		for range 3 {
			observeOffChainAgain(t, store, core.ReorgKindDeepReorg, booking, "0xf5a", journal)
		}
		assertStaysClosed(core.ReorgKindDeepReorg, booking)
	})

	t.Run("deep reorg, judged a false positive while the reader still says off chain", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a05"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5e", ""))
		closeOut(core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "explorer shows it at block 991; our node is lagging")
		observeOffChainAgain(t, store, core.ReorgKindDeepReorg, booking, "0xf5e", "")
		assertStaysClosed(core.ReorgKindDeepReorg, booking)
	})

	t.Run("deep reorg, credit fully reversed (the old special case)", func(t *testing.T) {
		f := setupVBFixture(t, pool, ctx)
		ls := postgres.NewLedgerStore(pool)
		credit, err := ls.PostJournal(ctx, f.journalInput(4242, postgrestest.UniqueKey("f5-credit"), decimal.NewFromInt(10)))
		require.NoError(t, err)

		const booking = "0192f000-0000-7000-8000-0000000f5a02"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5b", credit.UID))
		_, err = ls.ReverseJournal(ctx, credit.UID, "deep reorg, RUNBOOK §12")
		require.NoError(t, err)
		closeOut(core.ReorgKindDeepReorg, booking, core.ReorgDispositionReversed, "reversed per RUNBOOK §12")
		observeOffChainAgain(t, store, core.ReorgKindDeepReorg, booking, "0xf5b", credit.UID)
		assertStaysClosed(core.ReorgKindDeepReorg, booking)
	})

	t.Run("deep reorg, credit only partly reversed", func(t *testing.T) {
		f := setupVBFixture(t, pool, ctx)
		ls := postgres.NewLedgerStore(pool)
		credit, err := ls.PostJournal(ctx, f.journalInput(4243, postgrestest.UniqueKey("f5-credit-partial"), decimal.NewFromInt(10)))
		require.NoError(t, err)

		const booking = "0192f000-0000-7000-8000-0000000f5a03"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5c", credit.UID))
		_, err = ls.ReverseJournalFraction(ctx, credit.UID, 1, 2, "half", postgrestest.UniqueKey("f5-half"))
		require.NoError(t, err)
		closeOut(core.ReorgKindDeepReorg, booking, core.ReorgDispositionReversed, "reversed half, holder had spent the rest; rest written off")
		observeOffChainAgain(t, store, core.ReorgKindDeepReorg, booking, "0xf5c", credit.UID)
		assertStaysClosed(core.ReorgKindDeepReorg, booking)
	})

	t.Run("shallow reorg failed, tx really gone", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a04"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindShallowReorgFailed, booking, 1, "0xf5d", ""))
		closeOut(core.ReorgKindShallowReorgFailed, booking, core.ReorgDispositionFalsePositive, "tx gone, nothing owed")
		observeOffChainAgain(t, store, core.ReorgKindShallowReorgFailed, booking, "0xf5d", "")
		assertStaysClosed(core.ReorgKindShallowReorgFailed, booking)
	})
}

// TestDepositReorgStore_ContradictingObservationAfterResolveReopens: what
// DOES reopen a closed-out anomaly is an observation that contradicts the
// conclusion it was closed on -- in both directions, for both kinds. The
// operator's row and note stay untouched as history; the new episode is a
// normal open row at the observed conclusion, with its own state_version.
func TestDepositReorgStore_ContradictingObservationAfterResolveReopens(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	t.Run("deep reorg closed on 'gone' (fully reversed), tx comes back", func(t *testing.T) {
		f := setupVBFixture(t, pool, ctx)
		ls := postgres.NewLedgerStore(pool)
		credit, err := ls.PostJournal(ctx, f.journalInput(4244, postgrestest.UniqueKey("r3-credit"), decimal.NewFromInt(10)))
		require.NoError(t, err)

		const booking = "0192f000-0000-7000-8000-0000000f5a41"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3a", credit.UID))
		_, err = ls.ReverseJournal(ctx, credit.UID, "deep reorg, RUNBOOK §12")
		require.NoError(t, err)
		first, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok)
		require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionReversed, "reversed per RUNBOOK §12", first.StateVersion))

		// The in-window recheck sees the tx on chain again: the holder's
		// credit was reversed for a deposit that is real after all.
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
		reopened, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok, "a reversed credit whose tx came back is owed to the holder: back on the queue")
		assert.True(t, reopened.TxIncluded)
		assert.NotEqual(t, first.UID, reopened.UID)
		assert.NotEqual(t, first.StateVersion, reopened.StateVersion)
		assert.Equal(t, credit.UID, reopened.JournalUID, "the new episode names the same anomaly")
		assert.Equal(t, "0xr3a", reopened.TxHash)
		assert.Empty(t, reopened.Disposition)

		rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
		require.Len(t, rows, 2)
		assert.False(t, rows[0].IsOpen())
		assert.Equal(t, "reversed per RUNBOOK §12", rows[0].Resolution)

		// The same conclusion again is not a third episode, nor a flip.
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
		again, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok)
		assert.Equal(t, reopened.StateVersion, again.StateVersion)
		assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 2)
	})

	t.Run("deep reorg closed on 'back' (false positive), tx leaves again", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a42"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3b", ""))
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
		back, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok)
		require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "false alarm: tx back on chain", back.StateVersion))

		// handleReorg's order: the detection (writes nothing after a
		// close-out), then the observation (decides).
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3b", ""))
		_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.False(t, ok, "a detection alone does not reopen a closed-out anomaly")
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false))
		reopened, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok, "the tx left the chain again after the operator closed it as a false alarm")
		assert.False(t, reopened.TxIncluded)
		assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 2)

		// From here on it is a normal open row: detections bump it.
		before := reopened.LastSeenAt
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3b", ""))
		bumped, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
		require.True(t, ok)
		assert.True(t, bumped.LastSeenAt.After(before))
		assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 2)
	})

	t.Run("shallow reorg failed closed on 'gone', tx comes back", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a43"
		require.NoError(t, store.RecordReorg(ctx, core.ReorgKindShallowReorgFailed, booking, 1, "0xr3c", ""))
		first, ok := openReorgFor(t, store, booking, core.ReorgKindShallowReorgFailed)
		require.True(t, ok)
		require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindShallowReorgFailed, booking, core.ReorgDispositionFalsePositive, "tx gone, nothing owed", first.StateVersion))

		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindShallowReorgFailed, booking, true))
		reopened, ok := openReorgFor(t, store, booking, core.ReorgKindShallowReorgFailed)
		require.True(t, ok, "a failed deposit whose tx is on chain is owed to the holder")
		assert.True(t, reopened.TxIncluded)
	})

	t.Run("no anomaly history: an observation opens nothing", func(t *testing.T) {
		const booking = "0192f000-0000-7000-8000-0000000f5a44"
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
		require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false))
		assert.Empty(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg),
			"only a detection opens an anomaly's first episode")
	})
}

// TestDepositReorgStore_ResolveRequiresAValidDisposition: the close-out's
// disposition has no default, must suit the anomaly kind, and "reversed" is
// checked against the ledger. A refused close-out leaves the row open; an
// accepted one stores the disposition next to the note.
func TestDepositReorgStore_ResolveRequiresAValidDisposition(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	f := setupVBFixture(t, pool, ctx)
	ls := postgres.NewLedgerStore(pool)
	credit, err := ls.PostJournal(ctx, f.journalInput(4245, postgrestest.UniqueKey("r3-disp"), decimal.NewFromInt(10)))
	require.NoError(t, err)

	const booking = "0192f000-0000-7000-8000-0000000f5a51"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3d", credit.UID))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)

	for _, d := range []core.ReorgDisposition{"", core.ReorgDispositionCredited, "written_off"} {
		err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, d, "note", listed.StateVersion)
		require.ErrorIs(t, err, core.ErrInvalidInput, "disposition %q", d)
	}
	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionReversed, "reversed", listed.StateVersion)
	require.ErrorIs(t, err, core.ErrInvalidInput, "nothing reversed the journal yet: 'reversed' is a claim the ledger refutes")
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok, "refused close-outs leave the anomaly open")

	_, err = ls.ReverseJournalFraction(ctx, credit.UID, 1, 4, "quarter", postgrestest.UniqueKey("r3-quarter"))
	require.NoError(t, err)
	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionReversed, "reversed a quarter, rest written off", listed.StateVersion),
		"a partial reversal is a reversal; the note says how much")

	var disposition, resolution string
	require.NoError(t, pool.QueryRow(ctx, `SELECT disposition, resolution FROM deposit_reorgs WHERE booking_uid = $1::uuid`, booking).Scan(&disposition, &resolution))
	assert.Equal(t, string(core.ReorgDispositionReversed), disposition)
	assert.Equal(t, "reversed a quarter, rest written off", resolution)

	// Reversed with no journal on the anomaly at all.
	const noJournal = "0192f000-0000-7000-8000-0000000f5a52"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, noJournal, 1, "0xr3e", ""))
	nj, ok := openReorgFor(t, store, noJournal, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.ErrorIs(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, noJournal, core.ReorgDispositionReversed, "reversed", nj.StateVersion), core.ErrInvalidInput)
	// And on a booking with nothing open: still ErrNotFound.
	require.ErrorIs(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, "0192f000-0000-7000-8000-0000000f5a53", core.ReorgDispositionReversed, "reversed", 1), core.ErrNotFound)
}

// TestDepositReorgStore_ResolvedEpisodeIsFrozen pins migration 038's guard:
// the reopen rule compares later observations against a resolved row's
// tx_included, so that value -- and the rest of the close-out record --
// must not be writable after the fact, and a row may not be born resolved
// (it would become "the latest close-out" with whatever conclusion the
// writer chose).
func TestDepositReorgStore_ResolvedEpisodeIsFrozen(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a61"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xr3f", ""))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)

	requireCheckViolation := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(ctx, sql, args...)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr, "%s", sql)
		assert.Equal(t, "23514", pgErr.Code, "%s: %s", sql, pgErr.Message)
	}

	// Open row: closing it out without a disposition, or rewriting which
	// anomaly it records, is refused.
	requireCheckViolation(`UPDATE deposit_reorgs SET resolved_at = now(), resolution = 'x' WHERE booking_uid = $1::uuid`, booking)
	requireCheckViolation(`UPDATE deposit_reorgs SET tx_hash = '0xother' WHERE booking_uid = $1::uuid`, booking)
	requireCheckViolation(`UPDATE deposit_reorgs SET disposition = 'accepted_loss' WHERE booking_uid = $1::uuid`, booking)

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "written off", listed.StateVersion))

	// Resolved row: nothing changes, least of all the conclusion it was
	// closed on.
	requireCheckViolation(`UPDATE deposit_reorgs SET tx_included = TRUE WHERE booking_uid = $1::uuid`, booking)
	requireCheckViolation(`UPDATE deposit_reorgs SET disposition = 'false_positive' WHERE booking_uid = $1::uuid`, booking)
	requireCheckViolation(`UPDATE deposit_reorgs SET resolved_at = 'epoch', disposition = '' WHERE booking_uid = $1::uuid`, booking)

	// Born resolved, or with a disposition the kind does not take.
	requireCheckViolation(`INSERT INTO deposit_reorgs (uid, kind, booking_uid, chain_id, tx_hash, tx_included, resolved_at, resolution, disposition)
		VALUES (gen_random_uuid(), 'deep_reorg', $1::uuid, 1, '0xr3f', TRUE, now(), 'forged', 'false_positive')`, booking)
	requireCheckViolation(`INSERT INTO deposit_reorgs (uid, kind, booking_uid, chain_id, tx_hash, disposition)
		VALUES (gen_random_uuid(), 'shallow_reorg_failed', $1::uuid, 1, '0xr3f', 'reversed')`, booking)

	rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
	require.Len(t, rows, 1)
	assert.Equal(t, "written off", rows[0].Resolution)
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

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "written off", listed.StateVersion),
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
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a11"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf5e", ""))
	listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)

	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))

	err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "written off", listed.StateVersion)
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

	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "false alarm: tx back on chain", current.StateVersion))
	_, ok = openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	assert.False(t, ok)

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "again", current.StateVersion)
	assert.ErrorIs(t, err, core.ErrNotFound, "nothing open is still ErrNotFound, not ErrConflict")

	err = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "no view", 0)
	assert.ErrorIs(t, err, core.ErrInvalidInput, "a close-out must name the observation state it was decided on")

	// With nothing open, the close-out's conclusion (back on chain) again
	// writes nothing; the opposite opens a new episode (R-3, I-63).
	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
	rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].IsOpen())
	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, false))
	assert.Len(t, reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg), 2)
}

// TestDepositReorgStore_ResolveWithAnOlderEpisodesVersionNeverClosesANewOne:
// state_version comes from one table-wide sequence, so the version an
// operator copied for an episode that has since been closed (by someone
// else) and reopened cannot close the new episode they never looked at.
func TestDepositReorgStore_ResolveWithAnOlderEpisodesVersionNeverClosesANewOne(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	store := postgres.NewDepositReorgStore(pool)

	const booking = "0192f000-0000-7000-8000-0000000f5a31"
	require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xep", ""))
	first, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.NoError(t, store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "closed by A", first.StateVersion))

	// The tx comes back: contradicts A's close-out, a new episode opens.
	require.NoError(t, store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true))
	second, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
	require.True(t, ok)
	require.NotEqual(t, first.UID, second.UID)
	require.NotEqual(t, first.StateVersion, second.StateVersion)

	err := store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "closed by B from a stale listing", first.StateVersion)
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
// resolve first -> the observation contradicts the frozen conclusion and
// opens a new episode. The same in the other direction (closed on "gone",
// the tx comes back concurrently).
//
// No change (R-1, R-3): the recheck sees the same conclusion the operator
// decided on. The close-out must succeed in every round, whichever commits
// first, and nothing may reopen -- in particular not in resolve-first
// rounds, where the detection's UPDATE waits out the close-out and must then
// see it, rather than reopen from a snapshot taken while the row was open.
func TestDepositReorgStore_ConcurrentResolveAndRecheck(t *testing.T) {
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
				resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionFalsePositive, "false alarm: tx back on chain", listed.StateVersion)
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

	t.Run("conclusion flips the other way: never swallowed", func(t *testing.T) {
		var refused, reopened int
		for i := range rounds {
			booking := fmt.Sprintf("0192f000-0000-7000-8000-0000000f%04x", 0x5e00+i)
			require.NoError(t, store.RecordReorg(ctx, core.ReorgKindDeepReorg, booking, 1, "0xf61", ""))
			listed, ok := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
			require.True(t, ok)
			require.False(t, listed.TxIncluded)

			var (
				wg         sync.WaitGroup
				start      = make(chan struct{})
				resolveErr error
				recheckErr error
			)
			wg.Go(func() {
				<-start
				resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "written off", listed.StateVersion)
			})
			wg.Go(func() {
				<-start
				recheckErr = store.RecordReorgObservation(ctx, core.ReorgKindDeepReorg, booking, true)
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
			require.True(t, ok, "round %d: the tx came back after a close-out decided on 'gone'; the anomaly must be on the open queue (resolve err=%v)", i, resolveErr)
			assert.True(t, open.TxIncluded, "round %d", i)
		}
		t.Logf("rounds=%d recheck-first (resolve refused)=%d resolve-first (new episode opened)=%d", rounds, refused, reopened)
	})

	t.Run("conclusion unchanged: close-out always goes through, nothing reopens", func(t *testing.T) {
		var recheckFirst, resolveFirst int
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
			// The recheck issues more statements than the resolve; stagger the
			// resolve so both commit orders occur.
			resolveDelay := time.Duration(i%6) * 400 * time.Microsecond
			wg.Go(func() {
				<-start
				time.Sleep(resolveDelay)
				resolveErr = store.ResolveReorg(ctx, core.ReorgKindDeepReorg, booking, core.ReorgDispositionAcceptedLoss, "written off", listed.StateVersion)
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
			_, reopened := openReorgFor(t, store, booking, core.ReorgKindDeepReorg)
			require.False(t, reopened, "round %d: the recheck saw what the close-out was decided on; nothing may reopen", i)
			rows := reorgRowsFor(t, pool, booking, core.ReorgKindDeepReorg)
			require.Len(t, rows, 1, "round %d", i)
			// The detection's bump landed on the row before the close-out
			// iff last_seen_at moved; otherwise it met the closed row.
			if rows[0].LastSeenAt.After(listed.LastSeenAt) {
				recheckFirst++
			} else {
				resolveFirst++
			}
		}
		t.Logf("rounds=%d recheck-first=%d resolve-first=%d", rounds, recheckFirst, resolveFirst)
	})
}
