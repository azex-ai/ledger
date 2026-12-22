package postgrestest

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// AgeReservation moves a reservation into the past by `by`: created, updated
// and expiring that much earlier. A test can then act on a live reservation
// for as long as the machine needs and expire it when it chooses, instead of
// giving it a TTL of a second and racing it. The product's own expiry check
// is untouched; it reads the same column against the same clock.
//
// pool must be the superuser pool SetupDB returns: the timestamps are
// immutable to everyone else, by trigger.
func AgeReservation(t testing.TB, pool *pgxpool.Pool, uid string, by time.Duration) {
	t.Helper()
	require.EqualValues(t, 1, withoutTriggers(t, pool, `
		UPDATE reservations
		   SET created_at = created_at - $1::interval,
		       updated_at = updated_at - $1::interval,
		       expires_at = expires_at - $1::interval
		 WHERE uid = $2::uuid`, by, uid), "reservation %s", uid)
}

// AgeJournals moves the created_at of every journal written so far into the
// past by `by`, for sweeps that act on a journal's age. Entries keep theirs:
// it is their partition key, and those sweeps read the journal's.
func AgeJournals(t testing.TB, pool *pgxpool.Pool, by time.Duration) {
	t.Helper()
	require.Positive(t, withoutTriggers(t, pool,
		`UPDATE journals SET created_at = created_at - $1::interval`, by), "no journal to age")
}

// withoutTriggers runs one statement with the append-only and immutability
// triggers off, for that transaction only, and returns the rows it touched.
func withoutTriggers(t testing.TB, pool *pgxpool.Pool, sql string, args ...any) int64 {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, "SET LOCAL session_replication_role = replica")
	require.NoError(t, err)
	tag, err := tx.Exec(ctx, sql, args...)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return tag.RowsAffected()
}
