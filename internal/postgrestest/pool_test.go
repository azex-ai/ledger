package postgrestest

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

// stampedCopy is a pooled database under a per-process name, so no other
// process can claim it while a test pollutes it.
func stampedCopy(t *testing.T) (base, name string) {
	t.Helper()
	base = baseConnection(t)
	name = nextDatabaseName()
	require.NoError(t, copyTemplate(base, name, t.Name()))
	dropOnCleanup(t, base, name)
	require.NoError(t, stampPooled(base, name))
	return base, name
}

func connectTo(t *testing.T, base, name string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), databaseURL(t, base, name))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func maintenanceConn(t *testing.T, base string) *pgx.Conn {
	t.Helper()
	return connectTo(t, base, "postgres")
}

// pollution leaves behind everything a test may leave without changing the
// structure: rows in append-only tables, changed and deleted migration rows,
// used sequences, planner statistics.
const pollution = `
	SET session_replication_role = replica;
	INSERT INTO currencies (uid, code, name) SELECT gen_random_uuid(), 'C' || i, 'x' FROM generate_series(1, 50) i;
	INSERT INTO journal_types (uid, code, name) VALUES (gen_random_uuid(), 'left', 'left');
	INSERT INTO config_table_changes (table_name, old_row, new_row, changed_by) VALUES ('left', '{}', '{}', 'left');
	DELETE FROM classifications WHERE code = 'deposit';
	UPDATE classifications SET name = 'left' WHERE code = 'withdraw';
	UPDATE schema_migrations SET dirty = true;
	SELECT nextval('journals_id_seq') FROM generate_series(1, 7);
	SELECT setval('events_id_seq', 5000, false);
	ALTER SEQUENCE bookings_id_seq RESTART WITH 7000;
	RESET session_replication_role;`

func TestRestoreUndoesEverythingATestLeaves(t *testing.T) {
	ctx := context.Background()
	base, name := stampedCopy(t)
	var before string
	read := func(into *string) {
		require.NoError(t, onDatabase(base, name, func(ctx context.Context, conn *pgx.Conn) error {
			raw, err := contentsOf(ctx, conn)
			*into = string(raw)
			return err
		}))
	}
	read(&before)
	require.Contains(t, before, "Withdraw", "the migrations no longer seed rows; this test then no longer covers restoring them")

	for round := range 2 {
		conn := connectTo(t, base, name)
		_, err := conn.Exec(ctx, pollution)
		require.NoError(t, err)
		_, err = conn.Exec(ctx, "VACUUM ANALYZE")
		require.NoError(t, err)
		var polluted string
		read(&polluted)
		require.NotEqual(t, before, polluted)

		// A session the test never closed, inside a transaction that holds
		// locks and a temporary table.
		_, err = conn.Exec(ctx, "BEGIN; CREATE TEMP TABLE left_open (x int); LOCK TABLE journals IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)

		require.NoErrorf(t, restore(base, name), "round %d", round)
		require.Error(t, conn.Ping(ctx), "the previous user's session must be gone")

		var after string
		read(&after)
		require.JSONEq(t, before, after)

		next := connectTo(t, base, name)
		for _, sequence := range []string{"journals_id_seq", "events_id_seq", "bookings_id_seq"} {
			var id int
			require.NoError(t, next.QueryRow(ctx, "SELECT nextval($1::regclass)", sequence).Scan(&id))
			require.Equalf(t, 1, id, "%s starts over", sequence)
		}
		var stats int
		require.NoError(t, next.QueryRow(ctx, "SELECT count(*) FROM pg_statistic WHERE starelid >= 16384").Scan(&stats))
		require.Zero(t, stats, "planner statistics are gone")
		_, err = next.Exec(ctx, "INSERT INTO currencies (uid, code, name) VALUES (gen_random_uuid(), 'NEXT', 'next')")
		require.NoError(t, err)
		_, err = next.Exec(ctx, "INSERT INTO config_table_changes (table_name, old_row, new_row, changed_by) VALUES ('x', '{}', '{}', 'x')")
		require.NoError(t, err)
		_, err = next.Exec(ctx, "DELETE FROM config_table_changes")
		require.Error(t, err, "the append-only guards still hold after a restore")
	}
}

// TestRestoreUndoesBloatOfEmptyTables: a table that is empty again still has
// the file size, and the planner's row count, of what was in it.
func TestRestoreUndoesBloatOfEmptyTables(t *testing.T) {
	ctx := context.Background()
	base, name := stampedCopy(t)
	conn := connectTo(t, base, name)
	// Rolled back, inserted and deleted, and merely analyzed while empty.
	for _, sql := range []string{
		`BEGIN; INSERT INTO currencies (uid, code, name) SELECT gen_random_uuid(), 'C' || i, 'x' FROM generate_series(1, 5000) i; ROLLBACK`,
		`SET session_replication_role = replica;
		 INSERT INTO config_table_changes (table_name, old_row, new_row, changed_by) SELECT 'left', '{}', '{}', 'left' FROM generate_series(1, 5000);
		 DELETE FROM config_table_changes;
		 RESET session_replication_role`,
		`VACUUM ANALYZE reservations`,
	} {
		_, err := conn.Exec(ctx, sql)
		require.NoError(t, err)
	}
	const leftovers = `SELECT coalesce(string_agg(format('%s: %s bytes, reltuples %s', oid::regclass, pg_relation_size(oid), reltuples), '; ' ORDER BY oid), '')
		FROM pg_class WHERE oid = ANY (ARRAY['currencies', 'config_table_changes', 'reservations']::regclass[])
		  AND (pg_relation_size(oid) > 0 OR reltuples >= 0)`
	var left string
	require.NoError(t, conn.QueryRow(ctx, leftovers).Scan(&left))
	for _, table := range []string{"currencies", "config_table_changes", "reservations"} {
		require.Contains(t, left, table+":", "the test no longer leaves anything behind")
	}

	require.NoError(t, restore(base, name))
	require.NoError(t, connectTo(t, base, name).QueryRow(ctx, leftovers).Scan(&left))
	require.Empty(t, left)
}

// TestStructureSignatureSeesEveryChange applies each change in a transaction
// that is rolled back, so one database serves them all.
func TestStructureSignatureSeesEveryChange(t *testing.T) {
	base, name := stampedCopy(t)
	changes := map[string]string{
		"table added":              "CREATE TABLE left_behind (x int)",
		"table in another schema":  "CREATE SCHEMA other CREATE TABLE left_behind (x int)",
		"column added":             "ALTER TABLE journals ADD COLUMN left_behind text NOT NULL DEFAULT ''",
		"column default":           "ALTER TABLE currencies ALTER COLUMN exponent SET DEFAULT 2",
		"constraint dropped":       "ALTER TABLE classifications DROP CONSTRAINT classifications_code_key CASCADE",
		"index dropped":            "DROP INDEX uq_bookings_deposit_identity",
		"trigger disabled":         "ALTER TABLE journal_entries DISABLE TRIGGER journal_entries_no_update",
		"all triggers disabled":    "ALTER TABLE journal_entries DISABLE TRIGGER ALL",
		"trigger dropped":          "DROP TRIGGER journal_entries_no_update ON journal_entries",
		"trigger recreated":        "DROP TRIGGER journal_entries_no_update ON journal_entries; CREATE TRIGGER journal_entries_no_update BEFORE UPDATE ON journal_entries FOR EACH ROW WHEN (false) EXECUTE FUNCTION suppress_redundant_updates_trigger()",
		"function replaced":        "CREATE OR REPLACE FUNCTION check_journal_currency_balance() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'",
		"function setting":         "ALTER FUNCTION check_journal_currency_balance() SET search_path = public",
		"table grant":              "GRANT DELETE ON journals TO ledger_app",
		"table revoke":             "REVOKE INSERT ON journals FROM ledger_app",
		"column grant":             "GRANT UPDATE (name) ON currencies TO ledger_ro",
		"system function revoked":  "REVOKE EXECUTE ON FUNCTION pg_catalog.now() FROM PUBLIC",
		"default privileges":       "ALTER DEFAULT PRIVILEGES GRANT SELECT ON TABLES TO ledger_ro",
		"owner":                    "ALTER TABLE journals OWNER TO CURRENT_USER",
		"row security":             "ALTER TABLE journals ENABLE ROW LEVEL SECURITY",
		"sequence parameters":      "ALTER SEQUENCE journals_id_seq INCREMENT BY 5",
		"partition detached":       "ALTER TABLE journal_entries DETACH PARTITION journal_entries_default",
		"partition added":          "SELECT ledger_create_monthly_partition('journal_entries_y2040m01', '2040-01-01', '2040-02-01')",
		"publication":              "CREATE PUBLICATION left_behind",
		"comment":                  "COMMENT ON TABLE journals IS 'left'",
		"database setting":         "DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET work_mem = 65536', current_database()); END $$",
		"role setting in database": "DO $$ BEGIN EXECUTE format('ALTER ROLE ledger_app IN DATABASE %I SET work_mem = 65536', current_database()); END $$",
		"database grant":           "DO $$ BEGIN EXECUTE format('GRANT TEMPORARY ON DATABASE %I TO ledger_app', current_database()); END $$",
		"large object":             "SELECT lo_create(0)",
	}
	require.NoError(t, onDatabase(base, name, func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path = public")
		require.NoError(t, err)
		before, err := structureOf(ctx, conn)
		require.NoError(t, err)
		for label, change := range changes {
			t.Run(label, func(t *testing.T) {
				tx, err := conn.Begin(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				_, err = tx.Exec(ctx, change)
				require.NoError(t, err)
				after, err := structureOf(ctx, conn)
				require.NoError(t, err)
				require.NotEqual(t, before, after)
			})
		}
		again, err := structureOf(ctx, conn)
		require.NoError(t, err)
		require.Equal(t, before, again)
		return nil
	}))
}

// TestChangedDatabaseIsDroppedNotReused goes through SetupDB itself.
func TestChangedDatabaseIsDroppedNotReused(t *testing.T) {
	ctx := context.Background()
	var changed string
	t.Run("a test disables a guard and does not put it back", func(t *testing.T) {
		db := SetupDB(t)
		require.NoError(t, db.QueryRow(ctx, "SELECT current_database()").Scan(&changed))
		_, err := db.Exec(ctx, "ALTER TABLE journal_entries DISABLE TRIGGER journal_entries_no_update")
		require.NoError(t, err)
	})
	base := baseConnection(t)
	require.ErrorIs(t, restore(base, changed), errChanged)

	// Each claim holds on to its database, and new ones are only created
	// when no existing one is left, so the changed one's turn comes.
	for turn := 0; ; turn++ {
		var exists bool
		require.NoError(t, process.queryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", []any{changed}, &exists))
		if !exists {
			break
		}
		require.Less(t, turn, 50, "the changed database is still there")
		db := SetupDB(t)
		var name, enabled string
		require.NoError(t, db.QueryRow(ctx, "SELECT current_database(), (SELECT tgenabled::text FROM pg_trigger WHERE tgname = 'journal_entries_no_update' AND tgrelid = 'journal_entries'::regclass)").Scan(&name, &enabled))
		require.NotEqual(t, changed, name)
		require.Equal(t, "O", enabled)
	}
}

// markInvalid puts a database in the state PostgreSQL leaves it in when the
// server goes down in the middle of DROP DATABASE: it can only be dropped.
func markInvalid(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, process.exec("UPDATE pg_database SET datconnlimit = -2 WHERE datname = $1", name))
}

// TestInvalidDatabaseIsDroppedNotReused: one invalid database must not fail
// every test of every worktree with the same migrations.
func TestInvalidDatabaseIsDroppedNotReused(t *testing.T) {
	ctx := context.Background()
	var invalid string
	t.Run("a DROP is cut short", func(t *testing.T) {
		require.NoError(t, SetupDB(t).QueryRow(ctx, "SELECT current_database()").Scan(&invalid))
	})
	baseConnection(t)
	markInvalid(t, invalid)
	for turn := 0; ; turn++ {
		var exists bool
		require.NoError(t, process.queryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", []any{invalid}, &exists))
		if !exists {
			break
		}
		require.Less(t, turn, 50, "the invalid database is still there")
		SetupDB(t)
	}
}

func TestInvalidTemplateIsRebuilt(t *testing.T) {
	base := baseConnection(t)
	// A name of its own: other processes are copying the real template.
	template := pgtestenv.TemplatePrefix + fmt.Sprintf("%016x", time.Now().UnixNano())
	key := pgtestenv.SharedDatabaseLockKey(template)
	require.NoError(t, tryBuildTemplate(base, template, key))
	dropOnCleanup(t, base, template)
	ready, err := templateReady(template)
	require.NoError(t, err)
	require.True(t, ready)

	markInvalid(t, template)
	name := nextDatabaseName()
	done, err := tryCopyTemplate(template, key, name)
	require.NoError(t, err)
	require.False(t, done)
	require.NoError(t, tryBuildTemplate(base, template, key))
	done, err = tryCopyTemplate(template, key, name)
	require.NoError(t, err)
	require.True(t, done)
	dropOnCleanup(t, base, name)
}

func TestDatabasesInUseAreExclusive(t *testing.T) {
	ctx := context.Background()
	first, second := SetupDB(t), SetupDB(t)
	var a, b string
	require.NoError(t, first.QueryRow(ctx, "SELECT current_database()").Scan(&a))
	require.NoError(t, second.QueryRow(ctx, "SELECT current_database()").Scan(&b))
	require.NotEqual(t, a, b)
	got, err := holdPooled(a)
	require.NoError(t, err)
	require.False(t, got, "another test of this process")

	other := maintenanceConn(t, baseConnection(t))
	require.NoError(t, other.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)",
		pgtestenv.SharedDatabaseLockNamespace, pgtestenv.SharedDatabaseLockKey(a)).Scan(&got))
	require.False(t, got, "another process")
}

// TestParallelTestsKeepTheirDatabases: tests of one process that run at the
// same time never share a database, and one that ends (its database is
// released, restored for the next, or dropped) leaves the others alone.
func TestParallelTestsKeepTheirDatabases(t *testing.T) {
	const workers, rounds = 4, 6
	ctx := context.Background()
	var users sync.Map // database -> test using it
	for w := range workers {
		t.Run(fmt.Sprint("worker", w), func(t *testing.T) {
			t.Parallel()
			for round := range rounds {
				t.Run(fmt.Sprint("round", round), func(t *testing.T) {
					setup := SetupDB
					if (w+round)%3 == 0 {
						setup = SetupFreshDB
					}
					db := setup(t)
					var name string
					var session int
					require.NoError(t, db.QueryRow(ctx, "SELECT current_database()").Scan(&name))
					other, taken := users.LoadOrStore(name, t.Name())
					require.Falsef(t, taken, "%s is in use by %v", name, other)
					defer users.Delete(name)

					conn, err := db.Acquire(ctx)
					require.NoError(t, err)
					defer conn.Release()
					require.NoError(t, conn.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&session))
					// Long enough for other workers to end and start tests.
					for i := range 20 {
						SeedCurrency(t, db, fmt.Sprintf("W%dR%dI%d", w, round, i), "own")
						time.Sleep(5 * time.Millisecond)
					}
					var own, foreign, now int
					require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE code LIKE $1), count(*) FILTER (WHERE code LIKE 'W%R%I%' AND code NOT LIKE $1), pg_backend_pid()
						FROM currencies`, fmt.Sprintf("W%dR%dI%%", w, round)).Scan(&own, &foreign, &now))
					require.Equal(t, 20, own)
					require.Zero(t, foreign)
					require.Equal(t, session, now, "the session was ended by another test")
					if round%4 == 3 {
						// Not reusable: the next claim drops it while others run.
						_, err := db.Exec(ctx, "CREATE TABLE left_behind (x int)")
						require.NoError(t, err)
					}
				})
			}
		})
	}
}

// TestConnectionSlotsBelongToTests: advisory locks are re-entrant within the
// process's one session, so the server alone would let all tests of a process
// share one slot, and the first to end would free it.
func TestConnectionSlotsBelongToTests(t *testing.T) {
	const limit = 100 // more than other processes use
	base := baseConnection(t)
	s := &session{conn: maintenanceConn(t, base)}
	other := &session{conn: maintenanceConn(t, base)}
	acquire := func(owner string) int32 {
		got, err := s.tryAcquireSlot(owner, limit)
		require.NoError(t, err)
		require.True(t, got)
		return s.slots[owner].number
	}
	free := func(number int32) bool {
		got, err := other.tryLock(pgtestenv.ProcessSlotLockNamespace, number)
		require.NoError(t, err)
		if got {
			require.NoError(t, other.unlock(pgtestenv.ProcessSlotLockNamespace, number))
		}
		return got
	}

	a := acquire("TestA")
	b := acquire("TestB")
	require.NotEqual(t, a, b, "two tests need two slots")
	require.Equal(t, a, acquire("TestA"), "one test needs one slot, whatever it sets up")

	require.NoError(t, s.releaseSlot("TestA"))
	require.False(t, free(a), "TestA still has a database")
	require.NoError(t, s.releaseSlot("TestA"))
	require.False(t, free(b), "TestB still has a database")
	require.NoError(t, s.releaseSlot("TestB"))
	require.Empty(t, s.slots)
}

const failingHelperEnv = "LEDGER_TEST_FAILING_HELPER"

// TestFailingHelper is not a test of its own: other tests run it in a process
// of its own to see what a failing test reports.
func TestFailingHelper(t *testing.T) {
	switch os.Getenv(failingHelperEnv) {
	case "":
	case "SetupDB":
		SetupDB(t)
		t.Error("fails on purpose")
	case "SetupFreshDB":
		SetupFreshDB(t)
		t.Error("fails on purpose")
	case "leaked pool":
		sessionsWait = 200 * time.Millisecond
		pool, err := pgxpool.NewWithConfig(context.Background(), SetupDB(t).Config())
		require.NoError(t, err)
		var name string
		require.NoError(t, pool.QueryRow(context.Background(), "SELECT current_database()").Scan(&name))
		t.Logf("LEAKED %s", name)
	default:
		t.Fatal("unknown mode")
	}
}

func runFailingHelper(t *testing.T, mode string) (output string) {
	t.Helper()
	baseConnection(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestFailingHelper$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), failingHelperEnv+"="+mode, maxTestsEnv+"=100")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "the helper must fail; output:\n%s", out)
	return string(out)
}

func TestFailedTestLogsServerState(t *testing.T) {
	for _, mode := range []string{"SetupDB", "SetupFreshDB"} {
		t.Run(mode, func(t *testing.T) {
			out := runFailingHelper(t, mode)
			require.Contains(t, out, "fails on purpose")
			require.Contains(t, out, "server state: connections=")
		})
	}
}

// TestLeakedPoolFailsItsTest: a pool the test forgot to close would reconnect
// and write into the database of whichever test claims it next.
func TestLeakedPoolFailsItsTest(t *testing.T) {
	out := runFailingHelper(t, "leaked pool")
	require.Contains(t, out, "still connected to its database")
	_, after, found := strings.Cut(out, "LEAKED ")
	require.True(t, found, out)
	name, _, _ := strings.Cut(after, "\n")
	var exists bool
	require.NoError(t, process.queryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", []any{name}, &exists))
	require.False(t, exists, "a database somebody still writes to must not be reused")
}

const killedHelperEnv = "LEDGER_TEST_KILLED_HELPER"

// TestKilledProcessHelper is not a test of its own: it is the process that
// TestKilledProcessFreesItsDatabases kills.
func TestKilledProcessHelper(t *testing.T) {
	if os.Getenv(killedHelperEnv) == "" {
		return
	}
	ctx := context.Background()
	pooled, fresh := SetupDB(t), SetupFreshDB(t)
	var a, b string
	require.NoError(t, pooled.QueryRow(ctx, "SELECT current_database()").Scan(&a))
	require.NoError(t, fresh.QueryRow(ctx, "SELECT current_database()").Scan(&b))
	_, err := pooled.Exec(ctx, pollution)
	require.NoError(t, err)
	_, err = os.Stdout.WriteString("\nREADY " + a + " " + b + "\n")
	require.NoError(t, err)
	time.Sleep(5 * time.Minute)
}

func TestKilledProcessFreesItsDatabases(t *testing.T) {
	base := baseConnection(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestKilledProcessHelper$") //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), killedHelperEnv+"=1", maxTestsEnv+"=100")
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	var pooled, fresh string
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		if fields := strings.Fields(lines.Text()); len(fields) == 3 && fields[0] == "READY" {
			pooled, fresh = fields[1], fields[2]
			break
		}
	}

	exists := func(name string) (ok bool) {
		require.NoError(t, process.queryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", []any{name}, &ok))
		return ok
	}
	fp, err := prepareShared(base)
	require.NoError(t, err)
	sweep := func() { require.NoError(t, process.sweep(fp)) }
	alive := pooled != ""
	if alive {
		sweep()
		alive = exists(pooled) && exists(fresh)
	}
	require.NoError(t, cmd.Process.Kill())
	_ = cmd.Wait()
	require.True(t, alive, "the helper must have claimed two databases, and a sweep must leave them alone while it runs")

	// Its sessions end once the server notices the closed sockets.
	require.Eventually(t, func() bool { sweep(); return !exists(fresh) }, time.Minute, 200*time.Millisecond,
		"the killed process's own database is reclaimed")
	require.Eventually(t, func() bool {
		got, err := holdPooled(pooled)
		require.NoError(t, err)
		return got || !exists(pooled)
	}, time.Minute, 200*time.Millisecond, "the killed process's pooled database is free again")
	if !exists(pooled) {
		return // another live process already took and dropped it
	}
	defer func() { require.NoError(t, releasePooled(pooled)) }()
	require.NoError(t, restore(base, pooled))
}

// TestCleanupSparesDatabasesInUse covers both cleanup rules on made-up names.
func TestCleanupSparesDatabasesInUse(t *testing.T) {
	ctx := context.Background()
	base := baseConnection(t)
	holder := maintenanceConn(t, base)
	lock := func(namespace, key int32) {
		var got bool
		require.NoError(t, holder.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::int4, $2::int4)", namespace, key).Scan(&got))
		require.True(t, got)
	}
	create := func(name string) {
		require.NoError(t, process.exec("CREATE DATABASE "+pgx.Identifier{name}.Sanitize()))
		dropOnCleanup(t, base, name)
	}
	exists := func(name string) (ok bool) {
		require.NoError(t, process.queryRow("SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", []any{name}, &ok))
		return ok
	}

	// Far above any real pid.
	const deadPID, connectedPID, livePID = 2147480001, 2147480002, 2147480003
	lock(pgtestenv.ProcessLockNamespace, livePID)
	dead, connected, live := pgtestenv.DatabaseName(deadPID, 1), pgtestenv.DatabaseName(connectedPID, 1), pgtestenv.DatabaseName(livePID, 1)
	for _, name := range []string{dead, connected, live} {
		create(name)
	}
	connectTo(t, base, connected)

	shared := func(suffix string, createdAt time.Time, inUse bool) string {
		name := pgtestenv.PoolPrefix + "ffffffffffffffff_" + suffix
		// Locked while being made, as claimPooled does: a concurrent run may sweep.
		key := pgtestenv.SharedDatabaseLockKey(name)
		lock(pgtestenv.SharedDatabaseLockNamespace, key)
		create(name)
		if !createdAt.IsZero() {
			require.NoError(t, writeStamp(name, stamp{CreatedAt: createdAt}))
		}
		if !inUse {
			_, err := holder.Exec(ctx, "SELECT pg_advisory_unlock($1::int4, $2::int4)", pgtestenv.SharedDatabaseLockNamespace, key)
			require.NoError(t, err)
		}
		return name
	}
	old := time.Now().Add(-2 * pgtestenv.SharedDatabaseMaxAge)
	unfinished := shared("unfinish", time.Time{}, false)
	stale := shared("staleold", old, false)
	staleInUse := shared("staleuse", old, true)
	recent := shared("recentxx", time.Now(), false)

	require.NoError(t, process.sweep("0000000000000000"))
	require.False(t, exists(dead), "its process has exited")
	require.True(t, exists(connected), "somebody is connected")
	require.True(t, exists(live), "its process is alive")
	require.False(t, exists(unfinished), "its creator died")
	require.False(t, exists(stale), "outdated and unused")
	require.True(t, exists(staleInUse), "in use")
	require.True(t, exists(recent), "a concurrent worktree's")
}
