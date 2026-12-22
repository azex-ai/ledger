package pgtestenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Shared databases: unlike ledger_test_<pid>_<n>, which belongs to the one
// process that created it, a template and the reusable copies made from it
// outlive their creator and are shared by every test process whose migrations
// have the same fingerprint (internal/postgrestest/pool.go).
//
// Whoever builds, copies, uses or drops one holds the advisory lock
// (SharedDatabaseLockNamespace, SharedDatabaseLockKey(name)) on the cluster's
// `postgres` database. The lock lives exactly as long as the session, so a
// killed process frees what it held, and a database whose lock can be taken
// is in use by nobody.
const (
	TemplatePrefix = "ledger_test_tpl_"
	PoolPrefix     = "ledger_test_pool_"

	// SharedDatabaseMaxAge is how old a shared database may get before the
	// next run or cleanup that finds it unused drops it.
	SharedDatabaseMaxAge = 24 * time.Hour

	// Two-key advisory lock namespaces; arbitrary fixed values, distinct
	// from ProcessLockNamespace.
	SharedDatabaseLockNamespace int32 = 25731438
	ProcessSlotLockNamespace    int32 = 25731439
)

// sharedDatabaseName matches only the names internal/postgrestest generates.
var sharedDatabaseName = regexp.MustCompile(`^ledger_test_(tpl_[0-9a-f]{16}|pool_[0-9a-f]{16}_[0-9a-z]{8})$`)

// SharedDatabaseLockKey is the second advisory lock key of shared database
// name. Two names hashing alike only makes one look busy while the other is.
func SharedDatabaseLockKey(name string) int32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return int32(h.Sum32()) //nolint:gosec // any 32-bit pattern is a valid key
}

// SharedDatabaseCreatedAt reads created_at from the JSON stamp
// (COMMENT ON DATABASE) of a shared database. ok is false for a database that
// was never stamped, which means its creator died before finishing it.
func SharedDatabaseCreatedAt(comment string) (at time.Time, ok bool) {
	var stamp struct {
		CreatedAt time.Time `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(comment), &stamp); err != nil || stamp.CreatedAt.IsZero() {
		return time.Time{}, false
	}
	return stamp.CreatedAt, true
}

// DropStaleSharedDatabases drops the shared databases nobody is using that
// are unfinished (never stamped, or a DROP that did not complete) or older
// than maxAge; maxAge 0 drops every unused one. keep, when non-empty, exempts
// names containing it (the caller's own fingerprint). conn must be connected
// to the cluster's `postgres` database and must not itself hold any of the
// locks involved (advisory locks are re-entrant within a session).
func DropStaleSharedDatabases(ctx context.Context, conn *pgx.Conn, keep string, maxAge time.Duration) (dropped []string, err error) {
	candidates, err := names(ctx, conn, `SELECT datname FROM pg_database WHERE datname LIKE 'ledger\_test\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	var errs []error
	for _, db := range candidates {
		if !sharedDatabaseName.MatchString(db) || (keep != "" && strings.Contains(db, keep)) {
			continue
		}
		did, err := dropIfStale(ctx, conn, db, maxAge)
		if err != nil {
			errs = append(errs, fmt.Errorf("pgtestenv: stale shared database %s: %w", db, err))
			continue
		}
		if did {
			dropped = append(dropped, db)
		}
	}
	return dropped, errors.Join(errs...)
}

func dropIfStale(ctx context.Context, conn *pgx.Conn, db string, maxAge time.Duration) (dropped bool, err error) {
	key := SharedDatabaseLockKey(db)
	var got bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", SharedDatabaseLockNamespace, key).Scan(&got); err != nil {
		return false, err
	}
	if !got {
		return false, nil // in use
	}
	defer func() {
		_, unlockErr := conn.Exec(ctx, "SELECT pg_advisory_unlock($1::int4, $2::int4)", SharedDatabaseLockNamespace, key)
		err = errors.Join(err, unlockErr)
	}()
	// Read under the lock: the holder before us may have finished or dropped it.
	var comment string
	var invalid bool
	err = conn.QueryRow(ctx, `SELECT coalesce(shobj_description(oid, 'pg_database'), ''), datconnlimit = -2
		FROM pg_database WHERE datname = $1`, db).Scan(&comment, &invalid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if createdAt, ok := SharedDatabaseCreatedAt(comment); ok && !invalid && maxAge > 0 && time.Since(createdAt) < maxAge {
		return false, nil
	}
	if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)"); err != nil {
		return false, err
	}
	return true, nil
}
