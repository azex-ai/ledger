package ledger_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger"
	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
)

// TestRunInTx_UsesReadCommittedWhateverTheSessionDefault pins review item
// A-2 for the facade: RunInTx, and RunInTxWithOptions without an IsoLevel,
// open READ COMMITTED explicitly. A deployment whose sessions default to
// REPEATABLE READ used to fail every balance-locking write composed inside
// them with core.ErrInvalidInput. An explicit RepeatableRead is still the
// caller's choice and is still refused for writes.
func TestRunInTx_UsesReadCommittedWhateverTheSessionDefault(t *testing.T) {
	base := postgrestest.SetupDB(t)
	ctx := context.Background()
	dims := seedBarrierDims(t, base)

	cfg := base.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	svc, err := ledger.New(pool)
	require.NoError(t, err)

	post := func(tx *ledger.Service) error {
		_, err := tx.JournalWriter().PostJournal(ctx, dims.journal(postgrestest.UniqueKey("rr-runintx"), time.Time{}))
		return err
	}
	require.NoError(t, svc.RunInTx(ctx, post), "RunInTx")
	require.NoError(t, svc.RunInTxWithOptions(ctx, pgx.TxOptions{}, post), "RunInTxWithOptions without IsoLevel")
	require.ErrorIs(t, svc.RunInTxWithOptions(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, post), core.ErrInvalidInput,
		"an explicit RepeatableRead stays the caller's choice and still refuses balance writes")
}
