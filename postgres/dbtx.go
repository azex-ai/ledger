package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

// DBTX is the minimal database executor accepted by all postgres stores. Both
// *pgxpool.Pool and pgx.Tx satisfy this interface, so callers can bind stores
// to an existing transaction for atomic composition with their own writes.
//
// Use the standard constructors (NewLedgerStore, NewBookingStore, etc.) with a
// *pgxpool.Pool for standalone operation, or call ledger.Service.RunInTx to
// run a closure where every store is automatically rebound to a new
// transaction.
type DBTX interface {
	sqlcgen.DBTX // Exec, Query, QueryRow
	// Begin starts a transaction (on *pgxpool.Pool) or a savepoint (on pgx.Tx).
	Begin(ctx context.Context) (pgx.Tx, error)
}

// readCommitted is the isolation level of every read-write transaction a
// store opens for itself in pool mode.
//
// Balance-locking writes need READ COMMITTED: each statement after a lock
// wait must see what the previous holder committed, and acquireBalanceLocks
// refuses (core.ErrInvalidInput) under a fixed snapshot. A bare Begin would
// inherit the session's default_transaction_isolation, which belongs to the
// deployment, not to this library: a server, database or role default of
// REPEATABLE READ used to make every pool-mode write fail, and
// service.ExpirationService log one Error per reservation and release
// nothing (26-12-21 money-path review, A-2). Naming the level here makes the
// library's own transactions independent of that setting.
// TestStoreTransactionsDeclareIsolation fails on any Begin left in this
// package.
var readCommitted = pgx.TxOptions{IsoLevel: pgx.ReadCommitted}

// beginReadCommitted opens a pool-mode transaction at READ COMMITTED,
// whatever the session default is.
func beginReadCommitted(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	return pool.BeginTx(ctx, readCommitted)
}
