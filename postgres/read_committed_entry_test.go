package postgres_test

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/service"
)

// repeatableReadDefaultPool opens a second pool on base's database whose
// sessions default to REPEATABLE READ: a deployment that set
// default_transaction_isolation server-wide, or per role / database.
func repeatableReadDefaultPool(t *testing.T, base *pgxpool.Pool) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	cfg := base.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	// The setting really is in force for a transaction that does not name
	// its isolation level.
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var iso string
	require.NoError(t, tx.QueryRow(ctx, "SHOW transaction_isolation").Scan(&iso))
	require.Equal(t, "repeatable read", iso)
	return pool
}

// TestStoreOpenedTransactions_IgnoreRepeatableReadServerDefault pins review
// item A-2 (26-12-21 money-path review): every balance-locking write needs
// READ COMMITTED (acquireBalanceLocks), so the transactions the stores open
// themselves in pool mode must ask for it rather than inherit the session
// default. Before the fix a deployment with default_transaction_isolation =
// 'repeatable read' failed every pool-mode write with ErrInvalidInput, and
// service.ExpirationService logged one Error per reservation and released
// nothing, leaving every expired hold in place.
func TestStoreOpenedTransactions_IgnoreRepeatableReadServerDefault(t *testing.T) {
	t.Parallel()
	base := postgrestest.SetupDB(t)
	ctx := context.Background()
	f := setupVBFixture(t, base, ctx)
	pool := repeatableReadDefaultPool(t, base)
	const holder int64 = 97301

	// Fixture through a READ COMMITTED pool: two reservations that expire,
	// one active and one settling.
	rcLedger := postgres.NewLedgerStore(base)
	rcReserver := postgres.NewReserverStore(base, rcLedger, postgres.NewVerifiedBalanceStore(base, nil))
	fund, err := rcLedger.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("rr-fund"), decimal.NewFromInt(1000)))
	require.NoError(t, err)
	expiring, err := rcReserver.Reserve(ctx, core.ReserveInput{AccountHolder: holder, CurrencyUID: f.CurrencyUID,
		Amount: decimal.NewFromInt(30), IdempotencyKey: postgrestest.UniqueKey("rr-expire-active"), ExpiresIn: time.Hour})
	require.NoError(t, err)
	partial, err := rcReserver.Reserve(ctx, core.ReserveInput{AccountHolder: holder, CurrencyUID: f.CurrencyUID,
		Amount: decimal.NewFromInt(40), IdempotencyKey: postgrestest.UniqueKey("rr-expire-settling"), ExpiresIn: time.Hour})
	require.NoError(t, err)
	require.NoError(t, rcReserver.SettlePartial(ctx, core.SettlePartialInput{ReservationUID: partial.UID, Amount: decimal.NewFromInt(15), IdempotencyKey: postgrestest.UniqueKey("rr-partial")}))
	postgrestest.AgeReservation(t, base, expiring.UID, 2*time.Hour)
	postgrestest.AgeReservation(t, base, partial.UID, 2*time.Hour)

	// Everything below runs on the REPEATABLE READ-default pool.
	ledgerStore := postgres.NewLedgerStore(pool)
	reserver := postgres.NewReserverStore(pool, ledgerStore, postgres.NewVerifiedBalanceStore(pool, nil))

	expiration := service.NewExpirationService(postgres.NewRollupAdapter(pool), reserver, reserver, nil, nil, core.NewEngine())
	n, err := expiration.ExpireStaleReservations(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 2, n, "the sweep must release the active and finalize the settling reservation")
	for _, uid := range []string{expiring.UID, partial.UID} {
		var status string
		require.NoError(t, base.QueryRow(ctx, "SELECT status FROM reservations WHERE uid = $1::uuid", uid).Scan(&status))
		require.Contains(t, []string{string(core.ReservationStatusReleased), string(core.ReservationStatusSettled)}, status, "reservation %s", uid)
	}
	bd, err := ledgerStore.GetBalanceBreakdown(ctx, holder, f.CurrencyUID)
	require.NoError(t, err)
	require.True(t, bd.Locked.IsZero(), "no hold may survive the sweep: locked=%s", bd.Locked)

	// The other pool-mode writes that take balance locks.
	extra, err := ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("rr-extra"), decimal.NewFromInt(10)))
	require.NoError(t, err, "pool-mode PostJournal")
	_, err = ledgerStore.ReverseJournal(ctx, extra.UID, "rr-reverse")
	require.NoError(t, err, "pool-mode ReverseJournal")
	_, err = ledgerStore.ReverseJournalFraction(ctx, fund.UID, 1, 100, "rr-fraction", postgrestest.UniqueKey("rr-fraction"))
	require.NoError(t, err, "pool-mode ReverseJournalFraction")
	reserve := func(key string) *core.Reservation {
		r, err := reserver.Reserve(ctx, core.ReserveInput{AccountHolder: holder, CurrencyUID: f.CurrencyUID,
			Amount: decimal.NewFromInt(50), IdempotencyKey: postgrestest.UniqueKey(key), ExpiresIn: time.Hour})
		require.NoError(t, err, "pool-mode Reserve")
		return r
	}
	settled := reserve("rr-settle")
	require.NoError(t, reserver.Settle(ctx, core.SettleInput{ReservationUID: settled.UID, Amount: decimal.NewFromInt(50), IdempotencyKey: postgrestest.UniqueKey("rr-settle-op")}), "pool-mode Settle")
	released := reserve("rr-release")
	require.NoError(t, reserver.Release(ctx, core.ReleaseInput{ReservationUID: released.UID, IdempotencyKey: postgrestest.UniqueKey("rr-release-op")}), "pool-mode Release")
}

// TestStoreTransactionsDeclareIsolation keeps A-2 fixed: a store method that
// opens its own transaction with Begin (no options) inherits the session's
// default isolation, which the deployment controls. Every transaction the
// postgres package opens must go through BeginTx with an explicit level
// (beginReadCommitted for writes; reads that need one snapshot name
// RepeatableRead themselves).
func TestStoreTransactionsDeclareIsolation(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	fset := token.NewFileSet()
	var offenders []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		file, err := parser.ParseFile(fset, name, src, 0)
		require.NoError(t, err)
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Begin", "BeginFunc":
				offenders = append(offenders, fset.Position(call.Pos()).String())
			case "BeginTx":
				if len(call.Args) == 2 {
					if lit, ok := call.Args[1].(*ast.CompositeLit); ok && !hasField(lit, "IsoLevel") {
						offenders = append(offenders, fset.Position(call.Pos()).String()+" (BeginTx without IsoLevel)")
					}
				}
			}
			return true
		})
	}
	require.Empty(t, offenders, "transactions opened without an explicit isolation level")
}

func hasField(lit *ast.CompositeLit, field string) bool {
	for _, e := range lit.Elts {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
				return true
			}
		}
	}
	return false
}
