# Testing the checkout

Run `make test` for the root module's uncached race suite. Integration tests use
real PostgreSQL — no mocked DB — on **one server**, with no Docker,
testcontainers or second cluster:

- `DATABASE_URL` unset: the shared local instance
  `postgres://dev:dev@127.0.0.1:5432/postgres?sslmode=disable`
  (`internal/pgtestenv.DefaultDatabaseURL`; Homebrew `postgresql@18`).
- `DATABASE_URL` set: that **test** server instead (CI uses a service container).

The connecting user must be able to `CREATE DATABASE`, `CREATE ROLE` and run the
migrations' privileged statements; use a test superuser. An unreachable server
fails the run. Only `make test-short` / `go test -short` explicitly skips
PostgreSQL tests; neither a missing server nor a missing Docker daemon may turn
a full suite into a successful skip.

## Isolation on a shared server

- **Reused databases.** `postgrestest.SetupDB` hands a test a migrated database
  that earlier tests may have used and that later ones will use again. Creating
  and dropping one per test made every test force a checkpoint, which the whole
  shared server waits for. It is named `ledger_test_pool_<fingerprint>_<random>`
  and is used under an advisory lock held on the process's one administrative
  connection, so no two tests share it, and a killed process frees it.
  Before each use the fixture
  1. ends every other session on it;
  2. compares a signature of its structure (tables, constraints, indexes,
     triggers and whether they are enabled, functions, grants, owners,
     partitions, database-level and role-in-database settings) with the one
     recorded when it was created. **A changed database is dropped, never
     reused or repaired**;
  3. empties the tables that were used (also one that is empty again: its file
     size and row estimate would change query plans), puts back the rows and
     sequence positions the migrations left, clears planner statistics, and
     checks the result.

  A database that a server restart left half dropped (`datconnlimit = -2`)
  cannot be connected to; it is dropped and replaced at its next claim, and a
  template in that state is rebuilt.

  **Close every pool and connection a test opens.** One still connected after
  the test would write into the next test's database, so a test that leaves any
  fails (after a 30-second wait for the server to notice closed ones) and its
  database is dropped. What this cannot see is a leaked pool that has no
  connection open at that moment.

  The reset runs with `session_replication_role = replica` in one transaction of
  the fixture's own superuser connection. No product trigger or migration is
  relaxed for it. `internal/postgrestest/pool_test.go` pollutes a database on
  purpose and pins each of these steps.
- **Databases of their own.** A test that leaves the structure, grants or
  settings changed uses `SetupFreshDB` (a copy of the template, dropped
  afterwards) and says why at the call. Forgetting to is safe, only slower: the
  database is dropped at its next claim. `SetupRawDB` hands out an empty,
  unmigrated database to tests of `Migrate` itself and to the README and example
  programs, which migrate as a host would. Both are named
  `ledger_test_<pid>_<n>`.
- **Migrated template.** `ledger_test_tpl_<fingerprint>` is migrated once with
  `postgres.Migrate` by whichever process needs it first, and copied by all.
  The fingerprint covers the migrations, `postgres/migrate.go`, the connecting
  user and the server's current month (the migrations create partitions relative
  to `now()`), so worktrees with different migrations never share a database.
  State that migrations set on the database object itself, which a copy does not
  inherit, is re-applied (migration 030's `REVOKE TEMPORARY`; pinned by
  `TestTemplateCopyMatchesTheTemplate`).
- **Leftovers.** The first test of a process drops what killed runs left behind:
  `ledger_test_<pid>_<n>` databases whose process no longer holds its lock and
  that nobody is connected to, and shared databases that are unlocked and either
  unfinished or, for another fingerprint, older than 24 hours.
- **Connections.** At most 6 tests server-wide have databases at a time
  (`LEDGER_TEST_PG_MAX_TESTS`), whichever process, worktree or parallel test
  they are in; the others wait. A test and its subtests count once, however
  many databases they set up. Each pool from the fixture has at most 8
  connections: `TestLedgerStore_PostJournal_ConcurrentSameKey` and others
  race 8 or more callers. A connection the server refuses for lack of slots is
  retried for a minute.
- **Tracing.** `LEDGER_TEST_DB_TRACE=<file>` appends a line for every database
  created, dropped, reused or found changed (with the test that changed it).
- **Shared roles.** The production migrations create the cluster-wide roles
  `ledger_owner` / `ledger_app` / `ledger_ro` idempotently, exactly as a
  second ledger database on a production cluster would. Ordinary tests share
  them. Tests never change the shared roles' attributes (the hardening test
  uses private role names), and a test that logs in as `ledger_app` /
  `ledger_ro` sets only `postgrestest.SharedRolePassword`, so concurrent
  processes cannot invalidate each other's credentials. It does so through
  `postgrestest.SetSharedRolePassword`, under a transaction-scoped advisory
  lock on the server's `postgres` database: two simultaneous `ALTER ROLE`s of
  one role otherwise fail one side with `tuple concurrently updated`.
- **Role graph.** Tests that create throwaway migration-credential roles and
  assert the cluster-wide `ledger_owner` membership graph is unchanged hold
  `pgtestenv.RoleGraphTestLockKey` exclusively for their duration, so another
  process's runner role cannot appear in (or vanish from) their snapshot. `make db`
  (`scripts/dev-db.sh`, the local development database `ledger` on the same
  server) sets that same password on the three roles, so it and a running
  suite never break each other's logins. Until `ledger` is migrated nothing
  depends on the roles, and the cleanup below may drop them; re-run
  `make db` then.
- **Destructive roundtrip.** `TestMigrations_FullDownChainAndReapply` runs
  Up → full Down → Up, and the baseline's down script drops its roles. It runs
  on the same server through `postgrestest.SetupRoleIsolatedRawDB` and
  `postgrestest.NewRoleRewritingMigrationSource`: the embedded migrations are
  served with `ledger_owner` / `ledger_app` / `ledger_ro` rewritten to private
  `ledger_test_<pid>_<n>_{owner,app,ro}`, so the down chain drops only this
  test's roles. Production never goes through the rewrite:
  `postgres.NewMigrationSource` and `postgres.Migrate` serve the embedded files
  verbatim. `TestRoleRewritingSource_RenamesOnlyTheThreeRoles` pins that the
  rewrite renames every role token and nothing else.
  The test keeps an ordinary fixture (shared roles) alive throughout and
  asserts that its canary row, table owner and the shared `ledger_owner` OID
  are unchanged, that the private roles exist after each Up and are gone after
  the full Down, and that no roundtrip object is owned by or granted to a
  shared role.
- **Run lock and cleanup.** Every test process holds advisory lock
  `pgtestenv.RunLockKey` in shared mode (on the server's `postgres` database)
  from its first PostgreSQL test until it exits. `make test` then runs
  `go run ./internal/pgtestenv/pgtestclean`, whatever `go test` returned. It
  takes the cluster migration lock and the run lock exclusively, without
  waiting, and does nothing if either is busy — some ledger test process (any
  run, any worktree, any machine on that server) is still alive, and that
  run's own cleanup finishes the job. Holding both, it drops leftover
  `ledger_test_<pid>_<n>` databases, shared databases that are unfinished or
  older than 24 hours (fresh ones are kept for the next run), the suite's own
  test roles
  (`ledger_test_<pid>_<n>_{owner,app,ro}`, `ledger_noadmin_<n>`,
  `ledger_bootstrap_<n>`), and the shared `ledger_owner` / `ledger_app` /
  `ledger_ro` only when nothing in any database on the server depends on them
  (another project that installed the ledger into its own database keeps
  them). It touches no other names. A direct `go test` does not clean up;
  `make test-clean-db` runs the cleanup alone and drops every shared database too.

To check the server afterwards:

```sh
psql -h 127.0.0.1 -U dev -d postgres -c \
  "SELECT datname FROM pg_database WHERE datname LIKE 'ledger\_test\_%';" -c \
  "SELECT rolname FROM pg_roles WHERE rolname LIKE 'ledger\_%';"
```

Neither global package serialization nor retries are a substitute for
isolation.

## Parallel tests

Tests of package `postgres` call `t.Parallel()` first thing; `TestMain` runs at
most 4 at once (`-parallel` overrides it). A new test there should do the same.
It stays serial, with a `// Not parallel: <reason>` comment, when it

- changes state of the process, such as the tracing configuration;
- holds or contends for the server-wide migration lock for its own sake: the
  waits are polled every 2 seconds, and parallel tests that share the lock
  (`holdACLGuard`) would starve it;
- changes the membership or attributes of the shared `ledger_*` roles.

Serial tests run before all parallel ones, so they never overlap. These are not
reasons, because they end at the test's own database or transaction: waiting
for a lock (the helpers look only at `current_database()`), advisory locks
other than those on the `postgres` database, `SET LOCAL`, roles with names of
the test's own, letting a lease or TTL run out.

## Time in tests

A test must not need the machine to be fast. Two shapes fail on a busy one:
"do this before the 1-second TTL runs out" and "run the loop for 100 ms, then
expect a tick". Write these instead:

- Expiry or age: give the row a TTL of an hour, act on it, then move it into
  the past with `postgrestest.AgeReservation` / `AgeJournals`. They switch
  triggers off for their own transaction, because those timestamps are
  immutable; the product's expiry check runs unchanged.
- A background loop: `testwait.RunUntil` stops it when the awaited condition
  holds, not after a fixed time.
- "The other side is blocked by now": poll `pg_stat_activity` for the waiter
  (`waitAnyLockWaiter` in `postgres/`), do not sleep.
- "Refuses without doing the expensive work": `testwait.Cheaply` bounds the
  memory allocated, not the time.
- A timer inside the product: give it a clock the test advances
  (`service.WithSweepNowForTest`).

A timeout that only bounds a hang is fine; make it a minute.

## Modules and consumers

The root `./...` pattern does not cross Go module boundaries. Verify all four:

```sh
for module in . chains/evm anchors/r2 anchors/r2/internal/s3test; do
  (cd "$module" && go build ./... && go vet ./... && go test -race -timeout 15m -count=1 ./...)
done
make test-consumer
```

The R2 tests run against an in-process fake S3 server (`internal/s3test`,
gofakes3) -- no container, nothing to start. `make test-r2-s3server`
(`-tags s3server`) runs the same tests against a real S3-compatible server
that implements versioning and Object Lock (MinIO does), plus the one test
the fake cannot serve: Object Lock refusing to delete a retained version. The
server is `LEDGER_TEST_S3_ENDPOINT`, `LEDGER_TEST_S3_ACCESS_KEY_ID` and
`LEDGER_TEST_S3_SECRET_ACCESS_KEY`, by default a native MinIO on this machine
(`http://127.0.0.1:9000`, `minioadmin` / `minioadmin`; CI starts one in a
container). An unreachable server fails that target. Each ordinary test gets
its own `ledger-test-<random>` bucket, emptied and deleted afterwards. The
Object Lock test reuses one bucket, `ledger-test-worm`, with a random key
prefix per run: its objects carry a one-day COMPLIANCE retention, so neither
they nor a bucket holding them can be deleted before it expires -- a bucket
per run would leave one behind every time. EVM end-to-end tests need
Foundry's `anvil`; `make test-e2e` opts into their build tag. The Linux CI workflow
also runs three bounded 30-second fuzz jobs. Local unit or package checks do not
stand in for those jobs.

For the web workspace, install independent dependencies with `npm ci` in `web/`,
build `@azex/ledger-react` before its tests, run its typecheck and codegen check,
and run the host tests with `npx vitest run --config test/vitest.config.mts`.
`npm run build` checks the actual Next.js host. A packed SDK consumer check should
install the tarball in a temporary directory outside the checkout, without the
optional HeroUI peer, and verify the six non-Hero entrypoints; do not publish a
package merely to validate consumption.
