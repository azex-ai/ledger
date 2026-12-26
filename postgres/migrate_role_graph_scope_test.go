package postgres_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/postgrestest"
)

// TestLedgerOwnerMembership_IgnoresStrangersButSeesTheRunner pins the scope of
// the role-graph snapshot the TestMigrate_* tests compare before and after a
// run (ledgerOwnerMembership).
//
// Half one is why the scope exists: on the shared server, other test
// processes -- other copies of this suite, and other projects that install the
// ledger into their own databases -- grant their own migration roles
// ledger_owner and drop them again while these tests run. The whole-role
// snapshot this replaced failed TestMigrate_* on exactly those rows.
//
// Half two is that the scope gave nothing away: anything the credential
// itself does to the graph -- a residual self-grant, a widened option, a grant
// it hands to some other role -- still changes the snapshot.
func TestLedgerOwnerMembership_IgnoresStrangersButSeesTheRunner(t *testing.T) {
	ctx := context.Background()
	_ = postgrestest.SetupDB(t) // puts ledger_owner/app/ro on the cluster
	raw := postgrestest.SetupRawDB(t)

	admin, err := pgxpool.New(ctx, raw)
	require.NoError(t, err)
	defer admin.Close()

	runner, runnerURL := newMigrationRunner(t, admin, raw, "ledger_scope")
	before := ledgerOwnerMembership(t, admin, runner)
	require.NotEmpty(t, before, "sanity: the runner's own ADMIN grants must be in its snapshot")

	// Another process's migration role, granted and widened by the superuser
	// (as another project's test setup does), and one granted by a second
	// stranger: none of it is this credential's doing.
	stranger := newStrangerRole(t, admin, raw)
	strangerAdmin := newStrangerRole(t, admin, raw)
	mustExec(t, admin, fmt.Sprintf("GRANT ledger_owner TO %s WITH ADMIN TRUE, INHERIT FALSE, SET FALSE", pgxIdent(strangerAdmin)))
	mustExec(t, admin, fmt.Sprintf("GRANT ledger_owner TO %s WITH ADMIN FALSE, INHERIT FALSE, SET TRUE GRANTED BY %s",
		pgxIdent(stranger), pgxIdent(strangerAdmin)))
	mustExec(t, admin, fmt.Sprintf("GRANT ledger_app TO %s", pgxIdent(stranger)))
	assert.Equal(t, before, ledgerOwnerMembership(t, admin, runner),
		"other roles' memberships, in ledger_owner or any other ledger role, are not this credential's footprint")
	mustExec(t, admin, fmt.Sprintf("DROP ROLE %s", pgxIdent(stranger)))
	assert.Equal(t, before, ledgerOwnerMembership(t, admin, runner),
		"nor is another process dropping its role mid-run")

	// Now the credential itself. Each of these is something a broken Migrate
	// could leave behind; each must show up.
	asRunner, err := pgx.Connect(ctx, runnerURL)
	require.NoError(t, err)
	defer func() { _ = asRunner.Close(context.Background()) }()

	cases := []struct {
		name, do, undo string
	}{
		{
			name: "a residual self-grant",
			do:   fmt.Sprintf("GRANT ledger_owner TO %s WITH INHERIT FALSE, SET TRUE", pgxIdent(runner)),
			undo: fmt.Sprintf("REVOKE ledger_owner FROM %s", pgxIdent(runner)),
		},
		{
			name: "a grant handed to some other role",
			do:   fmt.Sprintf("GRANT ledger_owner TO %s", pgxIdent(strangerAdmin)),
			undo: fmt.Sprintf("REVOKE ledger_owner FROM %s", pgxIdent(strangerAdmin)),
		},
		{
			name: "a grant of another ledger role",
			do:   fmt.Sprintf("GRANT ledger_ro TO %s", pgxIdent(strangerAdmin)),
			undo: fmt.Sprintf("REVOKE ledger_ro FROM %s", pgxIdent(strangerAdmin)),
		},
	}
	for _, tc := range cases {
		_, err := asRunner.Exec(ctx, tc.do)
		require.NoError(t, err, tc.name)
		assert.NotEqual(t, before, ledgerOwnerMembership(t, admin, runner), "%s must change the snapshot", tc.name)
		_, err = asRunner.Exec(ctx, tc.undo)
		require.NoError(t, err, tc.name)
		assert.Equal(t, before, ledgerOwnerMembership(t, admin, runner), "and undoing %s restores it", tc.name)
	}

	// A widened option on the grant the credential already holds.
	mustExec(t, admin, fmt.Sprintf("GRANT ledger_owner TO %s WITH INHERIT TRUE", pgxIdent(runner)))
	assert.NotEqual(t, before, ledgerOwnerMembership(t, admin, runner), "a widened INHERIT option must change the snapshot")
}

// newStrangerRole creates a role that stands in for another test process's
// (or another project's) migration role and drops it when t finishes. Its
// name is in pgtestclean's namespace, so a killed run's leftover is reclaimed.
func newStrangerRole(t *testing.T, admin *pgxpool.Pool, raw string) string {
	t.Helper()
	name := fmt.Sprintf("ledger_stranger_%d", time.Now().UnixNano())
	mustExec(t, admin, "CREATE ROLE "+pgxIdent(name))
	t.Cleanup(func() {
		// Its own connection: the test's pool is closed by the time cleanups
		// run. Best effort, like newMigrationRunner's; pgtestclean reclaims a
		// leftover by name.
		c, err := pgx.Connect(context.Background(), raw)
		if err != nil {
			return
		}
		defer func() { _ = c.Close(context.Background()) }()
		_, _ = c.Exec(context.Background(), "DROP ROLE IF EXISTS "+pgxIdent(name))
	})
	return name
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), sql)
	require.NoError(t, err, sql)
}
