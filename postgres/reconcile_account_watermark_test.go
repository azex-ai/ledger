package postgres_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/service"
)

// rollupBetweenReads wraps the real adapter and runs one rollup batch right
// after the reconciler has read the account's checkpoints -- the moment a
// concurrent rollup worker can advance them.
type rollupBetweenReads struct {
	*postgres.RollupAdapter
	between func()
}

func (w rollupBetweenReads) GetCheckpoints(ctx context.Context, holder, currencyID int64) ([]service.BalanceCheckpoint, error) {
	cps, err := w.RollupAdapter.GetCheckpoints(ctx, holder, currencyID)
	w.between()
	return cps, err
}

// I-23 (2026-12-21 race audit F4): ReconcileAccount compares each
// checkpoint row with the entries up to that row's own watermark. Before the
// fix the entry sum re-read the watermark from balance_checkpoints in a
// second statement: a rollup that advanced the checkpoint in between paired
// the old balance with the new watermark, and a ledger with nothing wrong in
// it was reported as drifting by exactly the not-yet-rolled-up delta. The
// full reconciliation's checkpoint_balance check calls ReconcileAccount for
// every pair, so it inherited the false alarm. The rollup below runs in
// exactly that window, before and after the fix.
func TestReconcileAccount_ConcurrentRollupIsNotDrift(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	f := setupVBFixture(t, pool, ctx)
	const holder int64 = 97007
	ledgerStore := postgres.NewLedgerStore(pool)
	rollup := postgres.NewRollupAdapter(pool)
	rollupSvc := service.NewRollupService(rollup, rollup, rollup, rollup, core.NewEngine())
	post := func(amount int64) {
		_, err := ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("reconcile-snapshot"), decimal.NewFromInt(amount)))
		require.NoError(t, err)
	}

	post(100)
	_, err := rollupSvc.ProcessBatch(ctx, 100)
	require.NoError(t, err)
	post(7) // not rolled up yet

	advanced := false
	wrapped := rollupBetweenReads{RollupAdapter: rollup, between: func() {
		if advanced {
			return
		}
		advanced = true
		n, err := rollupSvc.ProcessBatch(ctx, 100)
		require.NoError(t, err)
		require.Positive(t, n, "the rollup must actually advance the checkpoint mid-reconcile")
	}}
	rec := service.NewReconciliationService(rollup, rollup, wrapped, rollup, core.NewEngine())
	res, err := rec.ReconcileAccount(ctx, holder, f.CurrencyUID)
	require.NoError(t, err)
	require.True(t, res.Balanced, "a rollup advancing the checkpoint is not drift: gap=%s details=%+v", res.Gap, res.Details)
}
