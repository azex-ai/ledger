package postgrestest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/azex-ai/ledger/internal/pgtestenv"
	ledgerpg "github.com/azex-ai/ledger/postgres"
)

// Reusable test databases.
//
//   - One template per fingerprint (everything that decides what a migrated
//     database looks like) is migrated once, by whichever process needs it
//     first, and copied by all of them.
//   - A pooled database is a copy of it that tests use one after another.
//     Using one means holding its advisory lock on this process's session
//     (pgtestenv/pool.go), so two tests never share one, and one whose user
//     was killed is free again as soon as the server notices.
//   - When it is created, a stamp (COMMENT ON DATABASE) records its creation
//     time, a signature of its structure, the rows the migrations left in it
//     and its sequence positions.
//   - Every claim ends the previous user's sessions, compares the structure
//     with the stamp, restores rows and sequences to the stamp and checks the
//     result. This happens at claim and not at release, because a killed test
//     never releases. A database that does not match is dropped, never
//     repaired.
//
// The product's triggers guard and audit these tables, so putting the rows of
// the migrations back would be refused or leave audit rows. The reset runs
// with session_replication_role = replica, which only a superuser may set and
// which lasts for that one transaction of the fixture's own connection: the
// triggers themselves are untouched, and are part of the signature.

// poolFormat is part of the fingerprint; bump it when the stamp, the
// signature or the way templates are made changes.
const poolFormat = "2"

// errChanged marks a pooled database that must not be reused.
var errChanged = errors.New("postgrestest: structure or contents differ from a freshly migrated database")

var pool struct {
	sync.Mutex
	fingerprint string
	swept       bool
	// held: advisory locks are re-entrant within a session, so other tests
	// of this process have to be kept off by this process.
	held     map[string]bool
	lastUser map[string]string
}

// claimPooled returns a pooled database restored to its freshly migrated
// state and locked for this process, creating one when none is free.
func claimPooled(base, test string) (string, error) {
	fp, err := prepareShared(base)
	if err != nil {
		return "", err
	}
	prefix := pgtestenv.PoolPrefix + fp + "_"
	candidates, err := process.queryNames("SELECT datname::text FROM pg_database WHERE starts_with(datname, $1) ORDER BY 1", prefix)
	if err != nil {
		return "", fmt.Errorf("postgrestest: list pooled databases: %w", err)
	}
	for _, name := range candidates {
		got, err := holdPooled(name)
		if err != nil {
			return "", err
		}
		if !got {
			continue
		}
		err = restore(base, name)
		if err == nil {
			trace("reuse", name, test)
			noteUser(name, test)
			return name, nil
		}
		if !errors.Is(err, errChanged) {
			return "", errors.Join(err, releasePooled(name))
		}
		trace("changed", name, fmt.Sprintf("%s (%v)", previousUser(name), err))
		if err := discardPooled(name, test); err != nil {
			return "", err
		}
	}

	name := prefix + strings.ToLower(rand.Text()[:8])
	// Locked before it exists: an unstamped pooled database that can be
	// locked is therefore always one whose creator died.
	got, err := holdPooled(name)
	if err != nil {
		return "", err
	}
	if !got {
		return "", fmt.Errorf("postgrestest: new database name %s is already locked", name)
	}
	err = copyTemplate(base, name, test)
	if err == nil {
		err = stampPooled(base, name)
	}
	if err != nil {
		return "", errors.Join(err, discardPooled(name, test))
	}
	noteUser(name, test)
	return name, nil
}

func holdPooled(name string) (bool, error) {
	pool.Lock()
	defer pool.Unlock()
	if pool.held[name] {
		return false, nil
	}
	got, err := process.tryLock(pgtestenv.SharedDatabaseLockNamespace, pgtestenv.SharedDatabaseLockKey(name))
	if err != nil {
		return false, fmt.Errorf("postgrestest: lock %s: %w", name, err)
	}
	if got {
		if pool.held == nil {
			pool.held = map[string]bool{}
		}
		pool.held[name] = true
	}
	return got, nil
}

// releasePooled gives a database back. An error means the lock was lost while
// the test ran, so another process may have been using the same database.
func releasePooled(name string) error {
	pool.Lock()
	defer pool.Unlock()
	delete(pool.held, name)
	return process.unlock(pgtestenv.SharedDatabaseLockNamespace, pgtestenv.SharedDatabaseLockKey(name))
}

func discardPooled(name, test string) error {
	trace("drop", name, test)
	err := process.exec("DROP DATABASE IF EXISTS " + pgx.Identifier{name}.Sanitize() + " WITH (FORCE)")
	return errors.Join(err, releasePooled(name))
}

// sessionsWait is how long the sessions of a finished test get to end: the
// server notices a closed connection a moment later, more on a busy machine.
var sessionsWait = 30 * time.Second

// remainingSessions returns how many clients are still connected to database
// name once sessionsWait is over, or 0 as soon as there are none.
func remainingSessions(name string) (left int, err error) {
	for deadline := time.Now().Add(sessionsWait); ; time.Sleep(20 * time.Millisecond) {
		err := process.queryRow("SELECT count(*) FROM pg_stat_activity WHERE datname = $1 AND backend_type = 'client backend'",
			[]any{name}, &left)
		if err != nil || left == 0 || time.Now().After(deadline) {
			return left, err
		}
	}
}

func noteUser(name, test string) {
	pool.Lock()
	defer pool.Unlock()
	if pool.lastUser == nil {
		pool.lastUser = map[string]string{}
	}
	pool.lastUser[name] = test
}

func previousUser(name string) string {
	pool.Lock()
	defer pool.Unlock()
	if test := pool.lastUser[name]; test != "" {
		return test
	}
	return "(another-process)"
}

// prepareShared returns the fingerprint of the databases this process shares
// and, once per process, removes what killed or outdated runs left behind.
func prepareShared(base string) (string, error) {
	pool.Lock()
	defer pool.Unlock()
	if pool.fingerprint == "" {
		fp, err := fingerprint(base)
		if err != nil {
			return "", err
		}
		pool.fingerprint = fp
	}
	if !pool.swept {
		pool.swept = true
		if err := process.sweep(pool.fingerprint); err != nil {
			return "", err
		}
	}
	return pool.fingerprint, nil
}

func (s *session) sweep(keep string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx := context.Background()
	orphans, orphanErr := pgtestenv.ReclaimOrphanDatabases(ctx, s.conn, os.Getpid())
	stale, staleErr := pgtestenv.DropStaleSharedDatabases(ctx, s.conn, keep, pgtestenv.SharedDatabaseMaxAge)
	for _, name := range append(orphans, stale...) {
		trace("drop", name, "(sweep)")
	}
	return errors.Join(orphanErr, staleErr)
}

// fingerprint digests what decides the state of a freshly migrated database:
// the migrations, the code that applies them, the connecting user (it owns
// the database), and the current UTC month, because the migrations create
// journal_entries partitions relative to now(), in UTC.
func fingerprint(base string) (string, error) {
	h := sha256.New()
	put := func(label string, data []byte) {
		_, _ = fmt.Fprintf(h, "%s %d\n", label, len(data))
		_, _ = h.Write(data)
	}
	put("format", []byte(poolFormat))

	src, err := ledgerpg.NewMigrationSource()
	if err != nil {
		return "", fmt.Errorf("postgrestest: fingerprint: %w", err)
	}
	defer func() { _ = src.Close() }()
	version, err := src.First()
	for ; err == nil; version, err = src.Next(version) {
		r, id, readErr := src.ReadUp(version)
		if readErr != nil {
			return "", fmt.Errorf("postgrestest: fingerprint: migration %d: %w", version, readErr)
		}
		body, readErr := io.ReadAll(r)
		if closeErr := r.Close(); readErr != nil || closeErr != nil {
			return "", fmt.Errorf("postgrestest: fingerprint: migration %d: %w", version, errors.Join(readErr, closeErr))
		}
		put(fmt.Sprintf("migration %d %s", version, id), body)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("postgrestest: fingerprint: list migrations: %w", err)
	}

	code, err := migrateSource()
	if err != nil {
		// Nothing says whether another process applies the migrations the
		// same way, so share with nobody.
		code = fmt.Appendf(nil, "%v, pid %d", err, os.Getpid())
	}
	put("migrate.go", code)

	var env string
	if err := process.queryRow("SELECT current_user || ' ' || to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM')", nil, &env); err != nil {
		return "", fmt.Errorf("postgrestest: fingerprint: %w", err)
	}
	put("server", []byte(env))
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// migrateSource reads postgres/migrate.go of the checkout under test. `go
// test` runs a package's tests in its directory; source paths recorded in the
// binary would not do, -trimpath removes them.
func migrateSource() ([]byte, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.HasPrefix(string(mod), "module github.com/azex-ai/ledger\n") {
			return os.ReadFile(filepath.Join(dir, "postgres", "migrate.go"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, errors.New("not in a checkout")
		}
		dir = parent
	}
}

// templateMu serialises template work within the process: the advisory lock
// around it is re-entrant for this process's one session.
var templateMu sync.Mutex

const templateWait = 10 * time.Minute

// copyTemplate creates database name as a copy of the migrated template,
// building the template first if there is none.
func copyTemplate(base, name, test string) error {
	fp, err := prepareShared(base)
	if err != nil {
		return err
	}
	template := pgtestenv.TemplatePrefix + fp
	key := pgtestenv.SharedDatabaseLockKey(template)
	templateMu.Lock()
	defer templateMu.Unlock()
	for deadline := time.Now().Add(templateWait); ; time.Sleep(lockPollInterval) {
		done, err := tryCopyTemplate(template, key, name)
		if err != nil {
			return fmt.Errorf("postgrestest: copy template %s: %w", template, err)
		}
		if done {
			trace("create", name, test)
			return applyDatabaseLevelMigrationState(name)
		}
		if err := tryBuildTemplate(base, template, key); err != nil {
			return fmt.Errorf("postgrestest: build template %s: %w", template, err)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("postgrestest: template %s not available after %s", template, templateWait)
		}
	}
}

// tryCopyTemplate copies the template under a shared lock, which other
// copiers may hold too and which keeps it from being dropped meanwhile. done
// is false when there is no finished template or somebody is building it.
func tryCopyTemplate(template string, key int32, name string) (done bool, err error) {
	var got bool
	if err := process.queryRow("SELECT pg_try_advisory_lock_shared($1::int4, $2::int4)",
		[]any{pgtestenv.SharedDatabaseLockNamespace, key}, &got); err != nil || !got {
		return false, err
	}
	defer func() {
		err = errors.Join(err, process.exec("SELECT pg_advisory_unlock_shared($1::int4, $2::int4)",
			pgtestenv.SharedDatabaseLockNamespace, key))
	}()
	ready, err := templateReady(template)
	if err != nil || !ready {
		return false, err
	}
	err = process.exec("CREATE DATABASE " + pgx.Identifier{name}.Sanitize() + " TEMPLATE " + pgx.Identifier{template}.Sanitize())
	return err == nil, err
}

// templateReady reports whether the template is finished -- its stamp is the
// last thing written -- and valid: one whose DROP was cut short by a server
// restart keeps its stamp but can only be dropped (datconnlimit -2).
func templateReady(template string) (bool, error) {
	var comment string
	var valid bool
	err := process.queryRow("SELECT coalesce(shobj_description(oid, 'pg_database'), ''), datconnlimit <> -2 FROM pg_database WHERE datname = $1",
		[]any{template}, &comment, &valid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	_, ok := pgtestenv.SharedDatabaseCreatedAt(comment)
	return ok && valid, err
}

// tryBuildTemplate builds the template unless another process is on it.
func tryBuildTemplate(base, template string, key int32) (err error) {
	got, err := process.tryLock(pgtestenv.SharedDatabaseLockNamespace, key)
	if err != nil || !got {
		return err
	}
	defer func() {
		err = errors.Join(err, process.unlock(pgtestenv.SharedDatabaseLockNamespace, key))
	}()
	ready, err := templateReady(template)
	if err != nil || ready {
		return err
	}
	quoted := pgx.Identifier{template}.Sanitize()
	// Unfinished or invalid, and unlocked: whoever built or dropped it died.
	if err := process.exec("DROP DATABASE IF EXISTS " + quoted + " WITH (FORCE)"); err != nil {
		return err
	}
	if err := process.exec("CREATE DATABASE " + quoted); err != nil {
		return err
	}
	trace("create", template, "(template)")
	u, err := urlOf(base, template)
	if err != nil {
		return err
	}
	// Migrate expects a pgx5:// URL for the pgx/v5 driver.
	if err := ledgerpg.Migrate(strings.Replace(u, "postgres://", "pgx5://", 1)); err != nil {
		return err
	}
	// The stamp takes the place of the database's comment, so a migration
	// that sets one would go unnoticed on every copy.
	var comment string
	if err := process.queryRow("SELECT coalesce(shobj_description(oid, 'pg_database'), '') FROM pg_database WHERE datname = $1",
		[]any{template}, &comment); err != nil {
		return err
	}
	if comment != "" {
		return fmt.Errorf("the migrations set COMMENT ON DATABASE (%q), which copies of the template do not get; "+
			"teach applyDatabaseLevelMigrationState and the stamp about it", comment)
	}
	// A connection to the template would block copying it.
	if err := process.exec("ALTER DATABASE " + quoted + " WITH ALLOW_CONNECTIONS false"); err != nil {
		return err
	}
	return writeStamp(template, stamp{CreatedAt: time.Now().UTC()})
}

func urlOf(base, database string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		// Do not wrap: url.Error echoes the raw URL, password included.
		return "", errors.New("postgrestest: parse database url: malformed")
	}
	u.Path = "/" + database
	return u.String(), nil
}

// stamp is the COMMENT ON DATABASE of a shared database. pgtestenv reads
// created_at, resetSQL reads rows and sequences.
type stamp struct {
	CreatedAt time.Time       `json:"created_at"`
	Structure string          `json:"structure"`
	Contents  json.RawMessage `json:"contents,omitempty"`
}

func writeStamp(database string, s stamp) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// COMMENT takes no parameters.
	return process.exec("COMMENT ON DATABASE " + pgx.Identifier{database}.Sanitize() + " IS '" +
		strings.ReplaceAll(string(raw), "'", "''") + "'")
}
