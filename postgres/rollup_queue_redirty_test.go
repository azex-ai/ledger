package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/service"
)

// seedRollupDimension returns real currencies.id / classifications.id values.
//
// These tests used to use literal ids (currency 1, classification 10): with no
// FK on rollup_queue and balance_checkpoints, a queue row could name a
// dimension that does not exist, and so could a test. Migration 022 added the
// constraints system_rollups always had, which is what these tests now have
// to satisfy -- the fixture is the part that was wrong, not the constraint.
func seedRollupDimension(t *testing.T, pool *pgxpool.Pool, suffix string) (currencyID, classificationID int64) {
	t.Helper()
	curUID := postgrestest.SeedCurrency(t, pool, "RQ-"+suffix, "Rollup Queue "+suffix)
	classUID := postgrestest.SeedClassification(t, pool, "rq_"+suffix, "Rollup Queue "+suffix, "debit", false)
	return postgrestest.InternalID(t, pool, "currencies", curUID),
		postgrestest.InternalID(t, pool, "classifications", classUID)
}

// TestRollupQueue_ReDirtyPreventsLostEnqueue pins the DB-level closure of the
// enqueue-coalescing gap: a journal (EnqueueRollup) that arrives while a worker
// is mid-processing a dimension must re-dirty the claimed queue row, and the
// worker's MarkRollupProcessed claim guard must then refuse to mark it processed
// — so the row stays pending and the new entries are not lost.
func TestRollupQueue_ReDirtyPreventsLostEnqueue(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	adapter := postgres.NewRollupAdapter(pool)
	adapter.SetClaimLease(2 * time.Minute) // claim comfortably in the future

	const holder = int64(100)
	currency, class := seedRollupDimension(t, pool, "a")

	// 1. A journal enqueues the dimension → one pending row.
	require.NoError(t, adapter.EnqueueRollup(ctx, holder, currency, class))

	// 2. Worker claims it (claimed_until set to now()+lease).
	items, err := adapter.DequeueRollupBatch(ctx, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	id := items[0].ID

	// 3. A second journal lands WHILE the row is claimed (mid-processing). With
	//    DO NOTHING this would be silently coalesced away; with DO UPDATE it
	//    re-dirties the row (claimed_until → NULL).
	require.NoError(t, adapter.EnqueueRollup(ctx, holder, currency, class))

	// 4. Worker tries to finish: the claim guard must make this a no-op because
	//    the row was re-dirtied (claim token no longer matches).
	marked, err := adapter.MarkRollupProcessed(ctx, id, items[0].ClaimedUntil)
	require.NoError(t, err)
	assert.False(t, marked, "re-dirtied claim must not be markable")

	// 5. The row must still be pending — the enqueue was NOT lost.
	pending, err := adapter.CountPendingRollups(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(1), pending, "re-dirtied row must remain pending, not be lost")

	// 6. And it must be re-dequeuable so the next cycle materialises the entries.
	items2, err := adapter.DequeueRollupBatch(ctx, 10)
	require.NoError(t, err)
	require.Len(t, items2, 1, "re-dirtied row must be re-claimable")
	assert.Equal(t, id, items2[0].ID)
}

// TestRollupQueue_MarkProcessedSucceedsWithoutRedirty pins the other half: a
// clean processing pass (no enqueue arrives during it) must mark the row
// processed, so the queue does not churn forever.
func TestRollupQueue_MarkProcessedSucceedsWithoutRedirty(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	adapter := postgres.NewRollupAdapter(pool)
	adapter.SetClaimLease(2 * time.Minute)

	const holder = int64(200)
	currency, class := seedRollupDimension(t, pool, "b")

	require.NoError(t, adapter.EnqueueRollup(ctx, holder, currency, class))

	items, err := adapter.DequeueRollupBatch(ctx, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)

	marked, err := adapter.MarkRollupProcessed(ctx, items[0].ID, items[0].ClaimedUntil)
	require.NoError(t, err)
	assert.True(t, marked, "valid claim must mark the row processed")

	pending, err := adapter.CountPendingRollups(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), pending, "cleanly-processed row must be marked processed")
}

// TestRollupQueue_StaleWorkerCannotMarkOrReleaseReclaimedRow pins the claim-token
// handshake. After a re-dirty lets a second worker re-claim the row, the first
// (stale) worker must be able to neither mark it processed nor release/penalize
// it — only the current owner can. Before the claim token, MarkRollupProcessed /
// ReleaseRollupClaim only checked "some claim exists", letting a stale worker
// clobber the live owner's claim (and, via release, falsely bump failed_attempts).
func TestRollupQueue_StaleWorkerCannotMarkOrReleaseReclaimedRow(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	adapter := postgres.NewRollupAdapter(pool)

	const holder = int64(400)
	currency, class := seedRollupDimension(t, pool, "c")

	require.NoError(t, adapter.EnqueueRollup(ctx, holder, currency, class))

	// Worker A claims with a 2-minute lease (tokenA).
	adapter.SetClaimLease(2 * time.Minute)
	itemsA, err := adapter.DequeueRollupBatch(ctx, 10)
	require.NoError(t, err)
	require.Len(t, itemsA, 1)
	tokenA := itemsA[0].ClaimedUntil

	// A journal re-dirties the claimed row (claimed_until → NULL).
	require.NoError(t, adapter.EnqueueRollup(ctx, holder, currency, class))

	// Worker B re-claims with a distinct 5-minute lease, so tokenB != tokenA.
	adapter.SetClaimLease(5 * time.Minute)
	itemsB, err := adapter.DequeueRollupBatch(ctx, 10)
	require.NoError(t, err)
	require.Len(t, itemsB, 1)
	require.Equal(t, itemsA[0].ID, itemsB[0].ID, "same row must be re-claimed")
	tokenB := itemsB[0].ClaimedUntil
	require.False(t, tokenA.Equal(tokenB), "claim tokens must differ between owners")

	// Stale worker A must NOT be able to mark B's row processed.
	marked, err := adapter.MarkRollupProcessed(ctx, itemsA[0].ID, tokenA)
	require.NoError(t, err)
	assert.False(t, marked, "stale worker must not mark a row it no longer owns")

	// Stale worker A's release must also no-op (must not clear B's claim).
	require.NoError(t, adapter.ReleaseRollupClaim(ctx, itemsA[0].ID, tokenA))

	// The current owner B can still finish its work.
	marked, err = adapter.MarkRollupProcessed(ctx, itemsB[0].ID, tokenB)
	require.NoError(t, err)
	assert.True(t, marked, "current owner must still be able to mark its claim processed")

	pending, err := adapter.CountPendingRollups(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(0), pending, "owner's mark must finalize the row")
}

// TestRollupQueue_CheckpointUpsertIsMonotonic pins the multi-worker safety guard:
// a writer carrying an OLDER snapshot (lower last_entry_id) must never regress a
// fresher checkpoint. This protects against two rollup workers processing the
// same dimension concurrently (possible once an enqueue re-dirties a claimed row).
//
// Since migration 034 the write is also conditional on the version the writer
// read (2026-12-21 race audit F3): a writer whose base is no longer the stored
// row is refused even when its watermark is higher. Both guards are pinned.
func TestRollupQueue_CheckpointUpsertIsMonotonic(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	adapter := postgres.NewRollupAdapter(pool)

	const holder = int64(300)
	currency, class := seedRollupDimension(t, pool, "d")

	read := func() *service.BalanceCheckpoint {
		cp, err := adapter.GetCheckpoint(ctx, holder, currency, class)
		require.NoError(t, err)
		require.NotNil(t, cp)
		return cp
	}
	write := func(balance, lastEntryID, expectedVersion int64) bool {
		applied, err := adapter.UpsertCheckpoint(ctx, service.BalanceCheckpoint{
			AccountHolder: holder, CurrencyID: currency, ClassificationID: class,
			Balance: decimal.NewFromInt(balance), LastEntryID: lastEntryID,
		}, expectedVersion)
		require.NoError(t, err)
		return applied
	}

	// Fresh checkpoint at last_entry_id = 100.
	require.True(t, write(500, 100, 0))
	v1 := read().Version
	require.Equal(t, int64(1), v1)

	// A second "first write" (a writer that also read no row) is refused.
	assert.False(t, write(999, 120, 0), "a writer that read no row must not overwrite one that appeared since")

	// Stale writer (older snapshot, last_entry_id = 50) must NOT regress it.
	assert.False(t, write(250, 50, v1), "stale upsert must be refused")
	cp := read()
	assert.Equal(t, int64(100), cp.LastEntryID, "stale upsert must not regress last_entry_id")
	assert.True(t, cp.Balance.Equal(decimal.NewFromInt(500)), "stale upsert must not regress balance")

	// Fresher writer (last_entry_id = 150) on the current version advances it.
	require.True(t, write(750, 150, v1))
	cp = read()
	assert.Equal(t, int64(150), cp.LastEntryID, "fresher upsert must advance the checkpoint")
	assert.True(t, cp.Balance.Equal(decimal.NewFromInt(750)), "fresher upsert must update balance")
	assert.Equal(t, v1+1, cp.Version, "every write bumps the version")

	// A writer still holding the old version is refused even with a higher
	// watermark: its balance was computed on a base that is gone.
	assert.False(t, write(1_000_000, 10_000, v1), "a write based on a superseded version must be refused")
	cp = read()
	assert.True(t, cp.Balance.Equal(decimal.NewFromInt(750)))
}
