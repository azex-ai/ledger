package postgrestest

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

// cleanupRecorder stands in for the testing.TB a fixture registers its
// cleanups on: it collects them so the test can run them while it is still
// in control, and records what they log. Every other method -- Errorf,
// FailNow and the rest -- goes to the real test, so a cleanup that reports a
// failure fails the test that drives it, which is exactly the regression the
// tests below are watching for.
type cleanupRecorder struct {
	testing.TB
	cleanups []func()
	logs     []string
}

func (r *cleanupRecorder) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }

func (r *cleanupRecorder) Logf(format string, args ...any) {
	r.logs = append(r.logs, fmt.Sprintf(format, args...))
}

// logsAbout returns the recorded lines that mention db. The fixture can log
// other things through the same TB (the first test of a process reports the
// orphan reclaim), which are not what these tests are about.
func (r *cleanupRecorder) logsAbout(db string) []string {
	var out []string
	for _, l := range r.logs {
		if strings.Contains(l, db) {
			out = append(out, l)
		}
	}
	return out
}

// runCleanups runs the collected cleanups in testing's order (LIFO).
func (r *cleanupRecorder) runCleanups() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
	r.cleanups = nil
}

// shortenDropBudget makes a blocked drop give up in about a second instead of
// a minute and a half, for the duration of t. No test in this package runs in
// parallel, so the package variables are not read concurrently.
func shortenDropBudget(t *testing.T, attempts int, perAttempt time.Duration) {
	t.Helper()
	oldAttempts, oldTimeout, oldBackoff := dropAttempts, dropAttemptTimeout, dropBackoff
	dropAttempts, dropAttemptTimeout, dropBackoff = attempts, perAttempt, 10*time.Millisecond
	t.Cleanup(func() { dropAttempts, dropAttemptTimeout, dropBackoff = oldAttempts, oldTimeout, oldBackoff })
}

// holdDatabaseLock makes DROP DATABASE of db wait: COMMENT ON DATABASE in an
// open transaction, from a session in another database, holds a lock on the
// database object that DROP DATABASE has to take, and WITH (FORCE) only
// terminates sessions connected to db itself. It is how a loaded server
// looks to a cleanup: the DROP is issued and does not finish in time. The
// returned function releases the lock.
func holdDatabaseLock(t *testing.T, base, db string) (release func()) {
	t.Helper()
	ctx := context.Background()
	maint, err := pgtestenv.MaintenanceURL(base)
	require.NoError(t, err)
	holder, err := pgx.Connect(ctx, maint)
	require.NoError(t, err)
	tx, err := holder.Begin(ctx)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, "COMMENT ON DATABASE "+pgx.Identifier{db}.Sanitize()+" IS 'held by cleanup_test'")
	require.NoError(t, err)
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		_ = tx.Rollback(context.Background())
		_ = holder.Close(context.Background())
	}
	t.Cleanup(release)
	return release
}

func databaseName(t *testing.T, connStr string) string {
	t.Helper()
	u, err := url.Parse(connStr)
	require.NoError(t, err)
	return strings.TrimPrefix(u.Path, "/")
}

func databaseExists(t *testing.T, base, db string) bool {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), base)
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.Background()) }()
	var ok bool
	require.NoError(t, conn.QueryRow(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", db).Scan(&ok))
	return ok
}

// TestDatabaseCleanup_ADropThatTimesOutIsLoggedNotFailed pins that a test
// whose own assertions passed is not turned red by its fixture failing to
// drop its database: on a shared server under load, `drop test database ...:
// context deadline exceeded` used to fail tests that had passed. The drop is
// logged with the database's name and left for the orphan reclaim, and the
// database is still there for it to reclaim.
func TestDatabaseCleanup_ADropThatTimesOutIsLoggedNotFailed(t *testing.T) {
	rec := &cleanupRecorder{TB: t}
	conn := SetupRawDB(rec)
	base := baseConnection(t)
	db := databaseName(t, conn)
	// Dropped for real at the end, on the full budget: registered before the
	// budget is shortened, so (cleanups being LIFO) it runs after it is back.
	t.Cleanup(func() { require.NoError(t, dropDatabase(base, db)) })
	shortenDropBudget(t, 2, 300*time.Millisecond)

	release := holdDatabaseLock(t, base, db)
	rec.runCleanups() // must not call t.Errorf (that would fail this test)
	release()

	logs := rec.logsAbout(db)
	require.Len(t, logs, 1, "the undropped database must be reported by name, once")
	require.Contains(t, logs[0], "does not fail the test")
	require.Contains(t, logs[0], "attempt 2 of 2", "after the whole attempt budget, not the first failure")
	require.True(t, databaseExists(t, base, db), "and it is left in place for the orphan reclaim")
}

// TestDatabaseCleanup_RetryRecoversFromATransientBlock pins the other half:
// a drop that is held up for less than the attempt budget still succeeds, so
// a loaded moment does not leave a database behind.
func TestDatabaseCleanup_RetryRecoversFromATransientBlock(t *testing.T) {
	rec := &cleanupRecorder{TB: t}
	conn := SetupRawDB(rec)
	base := baseConnection(t)
	db := databaseName(t, conn)
	t.Cleanup(func() { require.NoError(t, dropDatabase(base, db)) })
	shortenDropBudget(t, 3, time.Second)

	release := holdDatabaseLock(t, base, db)
	timer := time.AfterFunc(1200*time.Millisecond, release) // after attempt 1 has timed out
	defer timer.Stop()
	rec.runCleanups()

	require.Empty(t, rec.logsAbout(db), "the second attempt must have dropped it")
	require.False(t, databaseExists(t, base, db))
}

// TestRoleIsolatedCleanup_ALeftDatabaseLeavesItsRolesLoggedNotFailed: the
// private roles of SetupRoleIsolatedRawDB own objects in its database, so
// when the database could not be dropped DROP ROLE cannot succeed either --
// the "role cleanup fails too" knock-on seen on the shared server. Both are
// logged; neither fails the test; the roles are left for the same reclaim
// (which drops a pid's databases before its roles).
func TestRoleIsolatedCleanup_ALeftDatabaseLeavesItsRolesLoggedNotFailed(t *testing.T) {
	rec := &cleanupRecorder{TB: t}
	isolated := SetupRoleIsolatedRawDB(rec)
	base := baseConnection(t)
	db := isolated.Prefix

	admin, err := pgx.Connect(context.Background(), base)
	require.NoError(t, err)
	defer func() { _ = admin.Close(context.Background()) }()
	_, err = admin.Exec(context.Background(), "CREATE ROLE "+pgx.Identifier{isolated.Roles.Owner}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, dropDatabase(base, db))
		require.NoError(t, dropPrivateRoles(base, db, isolated.Roles))
	})
	shortenDropBudget(t, 2, 300*time.Millisecond)

	release := holdDatabaseLock(t, base, db)
	rec.runCleanups()
	release()

	logs := rec.logsAbout(db)
	require.Len(t, logs, 2, "the database and then its roles must each be reported")
	require.Contains(t, logs[0], "test database "+db)
	require.Contains(t, logs[1], "private roles of "+db)
	require.Contains(t, logs[1], errDatabaseStillExists.Error(), "without a doomed DROP ROLE retried against a live database")

	var exists bool
	require.NoError(t, admin.QueryRow(context.Background(),
		"SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", isolated.Roles.Owner).Scan(&exists))
	require.True(t, exists, "the role is left for the reclaim, not half-dropped")
}
