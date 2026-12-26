// Package pgtestenv holds the PostgreSQL test-environment facts shared by the
// integration fixture (internal/postgrestest) and the end-of-run cleanup
// command (internal/pgtestenv/pgtestclean): which server the suite connects
// to by default, how test databases and per-test roles are named, the lock
// every test process holds while it runs, and how a finished run removes what
// it created without touching anyone else's.
//
// The suite runs against ONE PostgreSQL cluster -- by default the machine's
// shared development instance -- and isolates by database name and role name,
// never by cluster. See docs/TESTING.md.
package pgtestenv

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// DefaultDatabaseURL is the server the integration suite uses when
// DATABASE_URL is unset: the shared local PostgreSQL on 127.0.0.1:5432 with
// its `dev` superuser. Test-only; never a production connection string.
const DefaultDatabaseURL = "postgres://dev:dev@127.0.0.1:5432/postgres?sslmode=disable"

// ClusterMigrationLockKey mirrors postgres.clusterMigrationLockKey (pinned
// equal by postgres/pgtestenv_lock_key_test.go). Migrate holds it exclusively
// on the cluster's `postgres` database for its whole run, and so does Clean,
// which makes cleanup mutually exclusive with every concurrent Migrate.
const ClusterMigrationLockKey int64 = 2573143714

// RunLockKey is the advisory lock (on the cluster's `postgres` database) that
// every ledger test process holds in SHARED mode from its first PostgreSQL
// test until it exits (HoldRunLock). Clean takes it EXCLUSIVELY: it succeeds
// only when no ledger test process -- of any run, any worktree, any machine
// pointed at this server -- is alive, and only then removes anything.
// Arbitrary fixed value; must not collide with ClusterMigrationLockKey.
const RunLockKey int64 = 2573143715

// SharedRolePasswordLockKey is the transaction-scoped advisory lock, taken
// on the cluster's `postgres` database (advisory locks are per database), held
// around ALTER ROLE ... PASSWORD on the shared roles so concurrent test
// processes never update the same pg_authid row at once
// (postgrestest.SetSharedRolePassword, scripts/dev-db.sh).
const SharedRolePasswordLockKey int64 = 2573143717

// ProcessLockNamespace is the first key of the two-key advisory lock
// (ProcessLockNamespace, pid) that every ledger test process holds
// EXCLUSIVELY (on the cluster's `postgres` database) for as long as it runs
// (HoldProcessLock). Holding it marks the process's own databases
// ledger_test_<pid>_* (and its private roles ledger_test_<pid>_<n>_*) as
// alive; a lock nobody holds means the process that created them has exited,
// so ReclaimOrphans may drop them. Two-key locks live in a different key space from the bigint locks
// above, so this cannot collide with them. Arbitrary fixed value.
const ProcessLockNamespace int32 = 25731437

// TemplateDatabaseName is the migrated template database of test process
// pid (n = 0, which DatabaseName's per-process counter never issues).
func TemplateDatabaseName(pid int) string {
	return DatabaseName(pid, 0)
}

// processScopedName matches the database and private-role names a test
// process creates (DatabaseName, and the roundtrip roles derived from it) and
// captures the creating process's pid.
var processScopedName = regexp.MustCompile(`^ledger_test_([0-9]+)_[0-9]+(_(owner|app|ro))?$`)

// HoldProcessLock takes (ProcessLockNamespace, pid) exclusively on conn, a
// connection to the cluster's `postgres` database that the caller keeps open
// for the rest of the process. It polls (try + wait) because a concurrent
// ReclaimOrphans holds the lock for a moment while it checks pid; it
// fails when ctx ends first, which means another LIVE test process on this
// server has the same pid (another machine or container pointed at it) --
// the template name would be shared, so the run must not continue.
func HoldProcessLock(ctx context.Context, conn *pgx.Conn, pid int) error {
	for {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", ProcessLockNamespace, int32(pid)).Scan(&got); err != nil {
			return fmt.Errorf("pgtestenv: take process lock: %w", err)
		}
		if got {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("pgtestenv: process lock for pid %d is held by another live test process on this server "+
				"(same pid on another machine or container), so this process's database names would collide: %w", pid, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ReclaimOrphans drops what test processes that have exited left on the
// server: their databases ledger_test_<pid>_<n> (the per-process template
// n = 0 and any per-test database whose t.Cleanup could not drop it, see
// postgrestest) and then their private roles ledger_test_<pid>_<n>_{owner,
// app,ro}. A pid's process has exited when its process lock
// (ProcessLockNamespace, pid) is free; ReclaimOrphans holds that lock while
// it drops, so the pid cannot start a run (HoldProcessLock polls) halfway
// through. A pid whose lock is held is alive and nothing of it is touched;
// nor is any name outside those patterns.
//
// ownPID is the calling process, which holds its own lock. The caller must
// call this after HoldProcessLock and BEFORE creating any database or role of
// its own: every ownPID name found then is a leftover of an earlier, exited
// process that had the same pid, and is dropped too -- otherwise the counter
// would collide with it.
//
// Every process has held its process lock from its first database onwards
// since 2026-11-15; a test binary older than that holds none and is not
// supported on a server shared with this one (its databases would look
// orphaned).
//
// ownPID 0 (pgtestclean, which is not a test process) reclaims only by lock.
//
// Best effort: a failure on one name is collected and the rest still runs.
// It returns what it dropped, and an error listing what it could not; the
// next process (or pgtestclean) retries those.
func ReclaimOrphans(ctx context.Context, base string, ownPID int) (dropped []string, err error) {
	maint, err := MaintenanceURL(base)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, maint)
	if err != nil {
		return nil, fmt.Errorf("pgtestenv: connect for orphan reclaim: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	dbs, err := names(ctx, conn, `SELECT datname FROM pg_database WHERE datname LIKE 'ledger\_test\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	roles, err := names(ctx, conn, `SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_test\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	type leftovers struct{ dbs, roles []string }
	byPID := map[int32]*leftovers{}
	var pids []int32
	add := func(name string, role bool) {
		m := processScopedName.FindStringSubmatch(name)
		if m == nil || (m[2] != "") != role {
			return
		}
		var pid int64
		if _, err := fmt.Sscan(m[1], &pid); err != nil || pid <= 0 || pid > int64(^uint32(0)>>1) {
			return
		}
		l, ok := byPID[int32(pid)]
		if !ok {
			l = &leftovers{}
			byPID[int32(pid)] = l
			pids = append(pids, int32(pid))
		}
		if role {
			l.roles = append(l.roles, name)
		} else {
			l.dbs = append(l.dbs, name)
		}
	}
	for _, db := range dbs {
		add(db, false)
	}
	for _, role := range roles {
		add(role, true)
	}

	var errs []error
	for _, pid := range pids {
		own := pid == int32(ownPID)
		if !own {
			var got bool
			if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", ProcessLockNamespace, pid).Scan(&got); err != nil {
				errs = append(errs, fmt.Errorf("pgtestenv: try process lock %d: %w", pid, err))
				continue
			}
			if !got {
				continue // its process is alive
			}
		}
		l := byPID[pid]
		for _, db := range l.dbs {
			if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)"); err != nil {
				errs = append(errs, fmt.Errorf("pgtestenv: drop orphan database %s: %w", db, err))
				continue
			}
			dropped = append(dropped, db)
		}
		for _, role := range l.roles {
			if _, err := conn.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()); err != nil {
				errs = append(errs, fmt.Errorf("pgtestenv: drop orphan role %s: %w", role, err))
				continue
			}
			dropped = append(dropped, role)
		}
		if !own {
			if _, err := conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1::int4, $2::int4)", ProcessLockNamespace, pid); err != nil {
				// The lock outlives this function on an open connection only
				// until the deferred Close; report, do not stop.
				errs = append(errs, fmt.Errorf("pgtestenv: release process lock %d: %w", pid, err))
			}
		}
	}
	return dropped, errors.Join(errs...)
}

// DefaultRoleNames are the cluster-wide roles the production migrations
// create. Ordinary tests share them (the migrations create them idempotently,
// exactly as a second ledger database on a production cluster would).
var DefaultRoleNames = []string{"ledger_owner", "ledger_app", "ledger_ro"}

// testDatabaseName matches only the names DatabaseName generates:
// ledger_test_<pid>_<counter>. A wt-assigned `ledger_test_<hex>` name or any
// other project's database never matches.
var testDatabaseName = regexp.MustCompile(`^ledger_test_[0-9]+_[0-9]+$`)

// testRoleName matches only roles the test suite itself creates: the private
// roundtrip roles ledger_test_<pid>_<n>_{owner,app,ro}, and the throwaway
// roles the migration-credential tests create and drop (left only by a killed
// run): ledger_noadmin_<nanos> / ledger_bootstrap_<nanos>, the
// postgres/newMigrationRunner credentials ledger_<scenario>_<nanos>, and
// ledger_stranger_<nanos>.
var testRoleName = regexp.MustCompile(`^(ledger_test_[0-9]+_[0-9]+_(owner|app|ro)|ledger_(noadmin|bootstrap|guard|window|squat|second|failrun|narrow|scope|stranger)_[0-9]+)$`)

// BaseURL returns DATABASE_URL (pgx5:// normalized to postgres://) or
// DefaultDatabaseURL.
func BaseURL() string {
	if configured := os.Getenv("DATABASE_URL"); configured != "" {
		return strings.Replace(configured, "pgx5://", "postgres://", 1)
	}
	return DefaultDatabaseURL
}

// DatabaseName is the name of the n-th test database created by process pid.
// The pid makes names unique across the package binaries `go test ./...`
// runs concurrently and across concurrent runs from different worktrees on
// the same machine.
func DatabaseName(pid int, n int64) string {
	return fmt.Sprintf("ledger_test_%d_%d", pid, n)
}

// MaintenanceURL points base at the cluster's `postgres` database, keeping
// everything else (the same rewrite postgres.Migrate uses for its lock).
func MaintenanceURL(base string) (string, error) {
	u, err := url.Parse(strings.Replace(base, "pgx5://", "postgres://", 1))
	if err != nil {
		// Do not wrap: url.Error echoes the raw URL, password included.
		return "", errors.New("pgtestenv: parse database url: malformed")
	}
	u.Path = "/postgres"
	return u.String(), nil
}

// HoldRunLock takes RunLockKey in SHARED mode on a dedicated connection and
// returns that connection, which the caller keeps open for the rest of the
// process: the lock is released when the process exits and the server drops
// the session. Shared holders never block one another; the only exclusive
// holder is Clean, for the few statements of a cleanup, so the poll ends
// quickly. try + poll instead of the blocking form because the repository
// pins that it contains no blocking session-level advisory lock
// (postgres/advisory_lock_shape_pin_test.go).
func HoldRunLock(ctx context.Context, base string) (*pgx.Conn, error) {
	maint, err := MaintenanceURL(base)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, maint)
	if err != nil {
		return nil, fmt.Errorf("pgtestenv: connect for run lock: %w", err)
	}
	for {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock_shared($1)", RunLockKey).Scan(&got); err != nil {
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("pgtestenv: take run lock: %w", err)
		}
		if got {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			_ = conn.Close(context.WithoutCancel(ctx))
			return nil, fmt.Errorf("pgtestenv: run lock held exclusively (a cleanup is running) for too long: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Clean removes what ledger test runs left on the server at base. It takes
// the cluster migration lock and RunLockKey, both EXCLUSIVELY and without
// waiting. If either is busy -- some ledger test process or Migrate is still
// running -- it removes only what EXITED test processes left
// (ReclaimOrphans: their databases and private roles, judged by process
// lock) and leaves the rest to a later cleanup. Holding both, it drops
//
//   - test databases ledger_test_<pid>_<n> and the suite's own test roles
//     (testRoleName) -- normally none beyond the per-process templates, since
//     every test drops its own; the rest are databases a test's cleanup could
//     not drop in time on a loaded server (postgrestest logs each one) and
//     leftovers of a killed run;
//   - the shared roles ledger_owner / ledger_app / ledger_ro, but only when
//     no database on the cluster depends on them (DROP ROLE refuses on any
//     pg_shdepend entry, in any database), so another project that installed
//     the ledger into its own database keeps them.
//
// No other name is ever touched.
func Clean(ctx context.Context, base string, log io.Writer) error {
	maint, err := MaintenanceURL(base)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, maint)
	if err != nil {
		return fmt.Errorf("pgtestenv: connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))

	// errs collects per-object failures and progress-log write failures; a
	// failed write is reported, never silently dropped, and never stops the
	// cleanup itself.
	var errs []error
	logf := func(format string, args ...any) {
		if _, err := fmt.Fprintf(log, format, args...); err != nil {
			errs = append(errs, fmt.Errorf("pgtestenv: write log: %w", err))
		}
	}

	for _, lock := range []struct {
		key  int64
		busy string
	}{
		{ClusterMigrationLockKey, "a Migrate is running on this server"},
		{RunLockKey, "another ledger test process is running on this server"},
	} {
		var locked bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lock.key).Scan(&locked); err != nil {
			return fmt.Errorf("pgtestenv: try lock %d: %w", lock.key, err)
		}
		if !locked {
			logf("pgtestclean: %s, so only what exited test processes left is removed; "+
				"the rest waits for a later cleanup (`make test-clean-db`)\n", lock.busy)
			dropped, err := ReclaimOrphans(ctx, base, 0)
			for _, name := range dropped {
				logf("pgtestclean: dropped leftover %s (its test process has exited)\n", name)
			}
			if err != nil {
				errs = append(errs, err)
			}
			if err := reportRemaining(ctx, conn, logf); err != nil {
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		}
		// Released when conn closes (deferred above) at the latest.
		defer func(key int64) {
			_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", key)
		}(lock.key)
	}

	dbs, err := names(ctx, conn, `SELECT datname FROM pg_database WHERE datname LIKE 'ledger\_test\_%' ORDER BY 1`)
	if err != nil {
		return err
	}
	for _, db := range dbs {
		if !testDatabaseName.MatchString(db) {
			continue
		}
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)"); err != nil {
			errs = append(errs, fmt.Errorf("drop leftover database %s: %w", db, err))
			continue
		}
		logf("pgtestclean: dropped leftover database %s\n", db)
	}

	roles, err := names(ctx, conn, `SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_%' ORDER BY 1`)
	if err != nil {
		return err
	}
	for _, role := range roles {
		if !testRoleName.MatchString(role) {
			continue
		}
		if _, err := conn.Exec(ctx, "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize()); err != nil {
			errs = append(errs, fmt.Errorf("drop leftover role %s: %w", role, err))
			continue
		}
		logf("pgtestclean: dropped leftover role %s\n", role)
	}

	for _, role := range DefaultRoleNames {
		var exists, depended bool
		if err := conn.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1),
			       EXISTS (SELECT 1 FROM pg_shdepend d JOIN pg_roles r ON r.oid = d.refobjid
			               WHERE d.refclassid = 'pg_authid'::regclass AND r.rolname = $1)
		`, role).Scan(&exists, &depended); err != nil {
			return fmt.Errorf("pgtestenv: inspect role %s: %w", role, err)
		}
		if !exists {
			continue
		}
		if depended {
			logf("pgtestclean: kept %s (objects in some database depend on it)\n", role)
			continue
		}
		if _, err := conn.Exec(ctx, "DROP ROLE "+pgx.Identifier{role}.Sanitize()); err != nil {
			// DROP ROLE refuses on any dependency the query above missed --
			// the safe outcome. Report it and keep going.
			logf("pgtestclean: kept %s (%v)\n", role, err)
			continue
		}
		logf("pgtestclean: dropped %s\n", role)
	}
	if err := reportRemaining(ctx, conn, logf); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// reportRemaining logs how many test databases and test roles are still on
// the server: the line a leak shows up on, whether or not this cleanup was
// allowed to remove anything.
func reportRemaining(ctx context.Context, conn *pgx.Conn, logf func(string, ...any)) error {
	objs, err := listTestObjects(ctx, conn)
	if err != nil {
		return err
	}
	var dbs, roles int
	for _, o := range objs {
		if o.Kind == "database" {
			dbs++
		} else {
			roles++
		}
	}
	logf("pgtestclean: %d ledger test database(s) and %d ledger test role(s) remain on the server "+
		"(pgtestclean -list names them)\n", dbs, roles)
	return nil
}

// TestObject is one ledger test database or test role on the server.
type TestObject struct {
	Kind string // "database" or "role"
	Name string
	// Owner is the test process the name belongs to -- "process <pid>
	// alive" or "process <pid> exited" -- or "" for a name not scoped to a
	// pid.
	Owner string
}

// List returns the ledger test databases and test roles on the server at
// base, each with whether the test process that created it is still alive.
// It changes nothing: a process lock it probes is released at once.
func List(ctx context.Context, base string) ([]TestObject, error) {
	maint, err := MaintenanceURL(base)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.Connect(ctx, maint)
	if err != nil {
		return nil, fmt.Errorf("pgtestenv: connect: %w", err)
	}
	defer conn.Close(context.WithoutCancel(ctx))
	objs, err := listTestObjects(ctx, conn)
	if err != nil {
		return nil, err
	}
	alive := map[int64]bool{}
	for i, o := range objs {
		m := processScopedName.FindStringSubmatch(o.Name)
		if m == nil {
			continue
		}
		var pid int64
		if _, err := fmt.Sscan(m[1], &pid); err != nil || pid <= 0 || pid > int64(^uint32(0)>>1) {
			continue
		}
		live, seen := alive[pid]
		if !seen {
			var got bool
			if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", ProcessLockNamespace, int32(pid)).Scan(&got); err != nil {
				return nil, fmt.Errorf("pgtestenv: probe process lock %d: %w", pid, err)
			}
			if got {
				if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1::int4, $2::int4)", ProcessLockNamespace, int32(pid)); err != nil {
					return nil, fmt.Errorf("pgtestenv: release probed process lock %d: %w", pid, err)
				}
			}
			live = !got
			alive[pid] = live
		}
		state := "exited"
		if live {
			state = "alive"
		}
		objs[i].Owner = fmt.Sprintf("process %d %s", pid, state)
	}
	return objs, nil
}

func listTestObjects(ctx context.Context, conn *pgx.Conn) ([]TestObject, error) {
	dbs, err := names(ctx, conn, `SELECT datname FROM pg_database WHERE datname LIKE 'ledger\_test\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	roles, err := names(ctx, conn, `SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	var out []TestObject
	for _, db := range dbs {
		if testDatabaseName.MatchString(db) {
			out = append(out, TestObject{Kind: "database", Name: db})
		}
	}
	for _, role := range roles {
		if testRoleName.MatchString(role) {
			out = append(out, TestObject{Kind: "role", Name: role})
		}
	}
	return out, nil
}

func names(ctx context.Context, conn *pgx.Conn, query string) ([]string, error) {
	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("pgtestenv: list: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
