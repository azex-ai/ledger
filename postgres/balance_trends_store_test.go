package postgres_test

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
)

func TestBalanceTrends_GapFill(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	ledgerStore := postgres.NewLedgerStore(pool)
	classStore := postgres.NewClassificationStore(pool)
	currencyStore := postgres.NewCurrencyStore(pool)
	trendsStore := postgres.NewBalanceTrendsStore(pool, ledgerStore)

	// Create currency and classification.
	usdt, err := currencyStore.CreateCurrency(ctx, core.CurrencyInput{Code: "USDT-TREND", Name: "Tether USD Trend", Exponent: 18})
	require.NoError(t, err)

	wallet, err := classStore.CreateClassification(ctx, core.ClassificationInput{
		Code:        "wallet_trend",
		Name:        "Wallet Trend",
		NormalSide:  core.NormalSideDebit,
		BalanceRole: core.BalanceRoleAvailable,
	})
	require.NoError(t, err)

	system, err := classStore.CreateClassification(ctx, core.ClassificationInput{
		Code:       "custodial_trend",
		Name:       "Custodial Trend",
		NormalSide: core.NormalSideCredit,
		IsSystem:   true,
	})
	require.NoError(t, err)

	jt, err := classStore.CreateJournalType(ctx, core.JournalTypeInput{Code: "deposit_trend", Name: "Deposit Trend"})
	require.NoError(t, err)

	userID := int64(9001)
	amount := decimal.NewFromInt(500)

	// Post a journal to generate entries.
	_, err = ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jt.UID,
		IdempotencyKey: postgrestest.UniqueKey("trend-j1"),
		Entries: []core.EntryInput{
			{AccountHolder: userID, CurrencyUID: usdt.UID, ClassificationUID: wallet.UID, EntryType: core.EntryTypeDebit, Amount: amount},
			{AccountHolder: -userID, CurrencyUID: usdt.UID, ClassificationUID: system.UID, EntryType: core.EntryTypeCredit, Amount: amount},
		},
		Source: "trend_test",
	})
	require.NoError(t, err)

	// Insert a snapshot for 3 days ago so we have a known historical balance.
	threeDaysAgo := time.Now().UTC().AddDate(0, 0, -3)
	threeDaysAgoDate := time.Date(threeDaysAgo.Year(), threeDaysAgo.Month(), threeDaysAgo.Day(), 0, 0, 0, 0, time.UTC)

	_, err = pool.Exec(ctx,
		`INSERT INTO balance_snapshots (account_holder, currency_id, classification_id, snapshot_date, balance)
		 VALUES ($1, (SELECT id FROM currencies WHERE uid=$2::uuid), (SELECT id FROM classifications WHERE uid=$3::uuid), $4, $5)
		 ON CONFLICT DO NOTHING`,
		userID, usdt.UID, wallet.UID, threeDaysAgoDate, "250.000000000000000000",
	)
	require.NoError(t, err)

	// Query trends for 5 days ending today.
	from := time.Now().UTC().AddDate(0, 0, -4)
	until := time.Now().UTC()

	points, err := trendsStore.GetBalanceTrends(ctx, core.BalanceTrendFilter{
		AccountHolder:     userID,
		CurrencyUID:       usdt.UID,
		ClassificationUID: wallet.UID,
		From:              from,
		Until:             until,
	})
	require.NoError(t, err)

	// We expect 5 data points (inclusive range).
	assert.Len(t, points, 5, "expected one point per day")

	// Points should be ordered ascending by date.
	for i := 1; i < len(points); i++ {
		assert.True(t, !points[i].Date.Before(points[i-1].Date),
			"points should be ordered ascending: %s < %s", points[i-1].Date, points[i].Date)
	}

	// The snapshot at day -3 should appear; days before it (day -4) are forward-filled
	// to zero (no prior snapshot); days after it are forward-filled to the snapshot value.
	day0 := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)
	assert.Equal(t, day0, points[0].Date)

	// Day -4 (index 0): no snapshot before this, so balance should be 0.
	assert.True(t, points[0].Balance.IsZero(), "day -4 balance: expected 0, got %s", points[0].Balance)

	// Day -3 (index 1): snapshot exists with balance 250.
	assert.True(t, points[1].Balance.Equal(decimal.NewFromInt(250)),
		"day -3 balance: expected 250, got %s", points[1].Balance)

	// Day -2 and -1 (index 2, 3): should be forward-filled from day -3 → 250.
	assert.True(t, points[2].Balance.Equal(decimal.NewFromInt(250)),
		"day -2 balance (gap-fill): expected 250, got %s", points[2].Balance)
	assert.True(t, points[3].Balance.Equal(decimal.NewFromInt(250)),
		"day -1 balance (gap-fill): expected 250, got %s", points[3].Balance)

	// Today (index 4): overridden by live balance (checkpoint+delta).
	// We posted 500 today so live balance should be 500.
	liveBalance := points[4].Balance
	assert.True(t, liveBalance.Equal(decimal.NewFromInt(500)),
		"today live balance override: expected 500, got %s", liveBalance)

	// Direction (2026-09-02 audit A-M1). The fixture above is exactly the one
	// that exposed it and it was already here -- a debit-normal, available
	// wallet with a DR of 500 -- but the only Inflow/Outflow assertion in the
	// repository was on an EMPTY account (TestBalanceTrends_EmptyAccount
	// below), where both are trivially zero. So the columns were never
	// checked for direction at all, and they reported this deposit of 500 as
	// an OUTFLOW of 500: the query tested entry_type without joining
	// classifications, which is backwards for every debit-normal role account
	// (main_wallet, locked) and accidentally right only for credit-normal
	// pending.
	//
	// "Inflow" means "made this dimension's balance go up", the same
	// definition holder.sql states for its net_amount. Two user-facing
	// surfaces describing one deposit must not disagree about which way it
	// went.
	assert.True(t, points[4].Inflow.Equal(decimal.NewFromInt(500)),
		"a 500 deposit into a debit-normal wallet is an INFLOW of 500, got %s", points[4].Inflow)
	assert.True(t, points[4].Outflow.IsZero(),
		"nothing left the wallet, so outflow must be 0, got %s", points[4].Outflow)
}

func TestBalanceTrends_CurrencyTotalAcrossClassifications(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := t.Context()
	store := postgres.NewLedgerStore(pool)
	trends := postgres.NewBalanceTrendsStore(pool, store)
	adapter := postgres.NewRollupAdapter(pool)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.AddDate(0, 0, -3)
	points := postgrestest.SeedCurrency(t, pool, "POINTS", "Points")
	credits := postgrestest.SeedCurrency(t, pool, "CREDITS", "Credits")
	wallet := postgrestest.SeedClassificationWithRole(t, pool, "wallet", "Wallet", "debit", false, "available")
	locked := postgrestest.SeedClassificationWithRole(t, pool, "locked", "Locked", "credit", false, "locked")
	contra := postgrestest.SeedClassification(t, pool, "issued", "Issued", "credit", true)
	jt := postgrestest.SeedJournalType(t, pool, "issue", "Issue")
	post := func(currency string, date time.Time) {
		t.Helper()
		_, err := store.PostJournal(ctx, core.JournalInput{
			JournalTypeUID: jt, IdempotencyKey: postgrestest.UniqueKey("issue"), EffectiveAt: date,
			Entries: []core.EntryInput{
				{AccountHolder: 42, CurrencyUID: currency, ClassificationUID: wallet, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(10)},
				{AccountHolder: 42, CurrencyUID: currency, ClassificationUID: locked, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(3)},
				{AccountHolder: -42, CurrencyUID: currency, ClassificationUID: contra, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(7)},
			},
		})
		require.NoError(t, err)
	}
	post(points, day.Add(23*time.Hour))
	post(credits, day)
	for class, amount := range map[string]int64{wallet: 10, locked: 3} {
		require.NoError(t, adapter.UpsertSnapshot(ctx, core.BalanceSnapshot{
			AccountHolder: 42, CurrencyUID: points, ClassificationUID: class, SnapshotDate: day, Balance: decimal.NewFromInt(amount),
		}))
	}
	post(points, day.Add(24*time.Hour))
	filter := core.BalanceTrendFilter{AccountHolder: 42, CurrencyUID: points, From: day, Until: today}
	rows, err := trends.GetBalanceTrends(ctx, filter)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	for i, want := range []string{"13", "26", "26", "26"} {
		assert.Equal(t, day.AddDate(0, 0, i), rows[i].Date)
		assert.Equal(t, want, rows[i].Balance.String())
		assert.Equal(t, []string{"13", "13", "0", "0"}[i], rows[i].Inflow.String())
		assert.True(t, rows[i].Outflow.IsZero())
	}
	filter.From = day.Add(23 * time.Hour).In(time.FixedZone("SGT", 8*3600))
	filter.Until = filter.From
	rows, err = trends.GetBalanceTrends(ctx, filter)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, day, rows[0].Date)
	assert.Equal(t, "13", rows[0].Balance.String())

	// Only the wallet changes. The sparse snapshot writer skips locked.
	// The window starts after the last stored value for that classification.
	next := day.AddDate(0, 0, 2)
	_, err = store.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jt, IdempotencyKey: postgrestest.UniqueKey("wallet-only"), EffectiveAt: next,
		Entries: []core.EntryInput{
			{AccountHolder: 42, CurrencyUID: points, ClassificationUID: wallet, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(5)},
			{AccountHolder: -42, CurrencyUID: points, ClassificationUID: contra, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(5)},
		},
	})
	require.NoError(t, err)
	sparse := postgres.NewSnapshotExtraStore(pool)
	for _, snap := range []struct {
		date    time.Time
		class   string
		balance int64
		written bool
	}{
		{day.AddDate(0, 0, 1), locked, 6, true},
		{next, wallet, 25, true},
		{next, locked, 6, false},
	} {
		written, err := sparse.UpsertSnapshotSparse(ctx, core.BalanceSnapshot{
			AccountHolder: 42, CurrencyUID: points, ClassificationUID: snap.class, SnapshotDate: snap.date, Balance: decimal.NewFromInt(snap.balance),
		})
		require.NoError(t, err)
		require.Equal(t, snap.written, written)
	}
	filter.From, filter.Until = next, next
	rows, err = trends.GetBalanceTrends(ctx, filter)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "31", rows[0].Balance.String())
	assert.Equal(t, "5", rows[0].Inflow.String())
	snapshots, err := adapter.GetSnapshotBalances(ctx, 42, points, next)
	require.NoError(t, err)
	assert.Equal(t, "6", findBalance(snapshots, 42, points, locked).String())
}

func TestBalanceTrends_NoSnapshots(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	ledgerStore := postgres.NewLedgerStore(pool)
	currencyStore := postgres.NewCurrencyStore(pool)
	trendsStore := postgres.NewBalanceTrendsStore(pool, ledgerStore)

	usdt, err := currencyStore.CreateCurrency(ctx, core.CurrencyInput{Code: "USDT-NOSN", Name: "USDT NoSnapshot", Exponent: 18})
	require.NoError(t, err)

	// Query trends for an account that has no entries or snapshots.
	from := time.Now().UTC().AddDate(0, 0, -2)
	until := time.Now().UTC()

	points, err := trendsStore.GetBalanceTrends(ctx, core.BalanceTrendFilter{
		AccountHolder:     int64(99999),
		CurrencyUID:       usdt.UID,
		ClassificationUID: "", // all
		From:              from,
		Until:             until,
	})
	require.NoError(t, err)
	// Should have 3 points (day -2, -1, today), all zero.
	assert.Len(t, points, 3)
	for _, p := range points {
		assert.True(t, p.Balance.IsZero(), "empty account balance should be zero, got %s", p.Balance)
		assert.True(t, p.Inflow.IsZero())
		assert.True(t, p.Outflow.IsZero())
	}
}

func TestBalanceTrends_UntilBeforeFrom(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	ledgerStore := postgres.NewLedgerStore(pool)
	trendsStore := postgres.NewBalanceTrendsStore(pool, ledgerStore)

	_, err := trendsStore.GetBalanceTrends(ctx, core.BalanceTrendFilter{
		AccountHolder: 1,
		CurrencyUID:   "cur-1",
		From:          time.Now(),
		Until:         time.Now().AddDate(0, 0, -1), // until before from
	})
	assert.ErrorIs(t, err, core.ErrInvalidInput)
}
