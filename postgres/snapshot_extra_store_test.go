package postgres_test

// F-M3 (2026-09-02 audit): SnapshotExtraStore.MergeWithLive had zero test
// coverage anywhere in the repo -- it is a pure consumer-facing API (no
// production code inside this library calls it), so its whole body could be
// swapped for `return nil, nil` and `go test ./...` stayed green.

import (
	"context"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/service"
)

// TestSnapshotExtraStore_MergeWithLive_SplicesTodayFromCheckpoint pins
// F-M3: given one historic snapshot day and today's live checkpoint balance,
// MergeWithLive over [historicDay, today] must return both -- the historic
// row as stored, and today synthesised from the live checkpoint (not the
// snapshot table, which has no row for today at all). A no-op
// implementation (`return nil, nil`) returns neither and goes red on the
// length assertion alone.
func TestSnapshotExtraStore_MergeWithLive_SplicesTodayFromCheckpoint(t *testing.T) {
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	store, deps := setupInvariantsFixture(t, pool, ctx)
	rollup := postgres.NewRollupAdapter(pool)
	extra := postgres.NewSnapshotExtraStore(pool)

	holder := int64(9401)
	historicDay := time.Date(time.Now().UTC().Year(), time.Now().UTC().Month(), time.Now().UTC().Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	today := time.Date(time.Now().UTC().Year(), time.Now().UTC().Month(), time.Now().UTC().Day(), 0, 0, 0, 0, time.UTC)

	// A historic snapshot row, written the normal way.
	require.NoError(t, rollup.UpsertSnapshot(ctx, core.BalanceSnapshot{
		AccountHolder:     holder,
		CurrencyUID:       deps.Currency,
		ClassificationUID: deps.MainWallet,
		SnapshotDate:      historicDay,
		Balance:           decimal.NewFromInt(100),
	}))

	// Today's checkpoint, written directly (as the rollup worker would),
	// deliberately a value no journal entry in this test produces -- proves
	// MergeWithLive reads the checkpoint, not derives a number independently.
	curInternal := postgrestest.InternalID(t, pool, "currencies", deps.Currency)
	clsInternal := postgrestest.InternalID(t, pool, "classifications", deps.MainWallet)
	require.NoError(t, rollup.UpsertCheckpoint(ctx, service.BalanceCheckpoint{
		AccountHolder:    holder,
		CurrencyID:       curInternal,
		ClassificationID: clsInternal,
		Balance:          decimal.NewFromInt(250),
		LastEntryID:      0,
		LastEntryAt:      time.Now().UTC(),
	}))

	got, err := extra.MergeWithLive(ctx, holder, deps.Currency, historicDay, today)
	require.NoError(t, err)
	require.Len(t, got, 2, "must return the historic day and today's live-checkpoint row")

	byDate := map[string]core.BalanceSnapshot{}
	for _, s := range got {
		byDate[s.SnapshotDate.Format("2006-01-02")] = s
	}
	require.Contains(t, byDate, historicDay.Format("2006-01-02"))
	require.Contains(t, byDate, today.Format("2006-01-02"))
	assert.True(t, byDate[historicDay.Format("2006-01-02")].Balance.Equal(decimal.NewFromInt(100)),
		"historic day must come from the snapshot table unchanged")
	assert.True(t, byDate[today.Format("2006-01-02")].Balance.Equal(decimal.NewFromInt(250)),
		"today must be synthesised from the live checkpoint, not the snapshot table")

	trends := postgres.NewBalanceTrendsStore(pool, store)
	for _, class := range []string{"", deps.MainWallet} {
		points, err := trends.GetBalanceTrends(ctx, core.BalanceTrendFilter{
			AccountHolder: holder, CurrencyUID: deps.Currency, ClassificationUID: class,
			From: today, Until: today,
		})
		require.NoError(t, err)
		require.Len(t, points, 1)
		assert.Equal(t, "250", points[0].Balance.String())
	}

	// An instant just after midnight in Asia is still on the previous UTC day.
	instant := historicDay.Add(16 * time.Hour).In(time.FixedZone("SGT", 8*3600))
	for i, sparse := range []bool{false, true} {
		snap := core.BalanceSnapshot{
			AccountHolder: holder + 10 + int64(i), CurrencyUID: deps.Currency, ClassificationUID: deps.MainWallet,
			SnapshotDate: instant, Balance: decimal.NewFromInt(3),
		}
		if sparse {
			ok, err := extra.UpsertSnapshotSparse(ctx, snap)
			require.NoError(t, err)
			require.True(t, ok)
		} else {
			require.NoError(t, rollup.UpsertSnapshot(ctx, snap))
		}
		positions, err := rollup.GetSnapshotBalances(ctx, snap.AccountHolder, deps.Currency, instant)
		require.NoError(t, err)
		assert.Len(t, positions, 1)
	}

	// The rollup worker has not processed this posting yet. Both a holder
	// with a checkpoint and a new holder must see their live delta.
	for _, id := range []int64{holder, holder + 1} {
		_, err := store.PostJournal(ctx, core.JournalInput{
			JournalTypeUID: deps.JournalType, IdempotencyKey: postgrestest.UniqueKey("after-checkpoint"),
			Entries: []core.EntryInput{
				{AccountHolder: id, CurrencyUID: deps.Currency, ClassificationUID: deps.MainWallet, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(5)},
				{AccountHolder: -id, CurrencyUID: deps.Currency, ClassificationUID: deps.Custodial, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(5)},
			},
		})
		require.NoError(t, err)
	}
	future := today.AddDate(0, 0, 1)
	got, err = extra.MergeWithLive(ctx, holder, deps.Currency, future, future)
	require.NoError(t, err)
	assert.Empty(t, got, "today is outside this window")
	for id, want := range map[int64]string{holder: "255", holder + 1: "5"} {
		got, err = extra.MergeWithLive(ctx, id, deps.Currency, today, today)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, want, got[0].Balance.String())
	}
}
