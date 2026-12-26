package postgrestest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

// TestTemplateCopyMatchesTheTemplate pins SetupDB's template copy against
// the migrated template it was copied from, on the two pieces of state that
// live on the DATABASE object and that CREATE DATABASE ... TEMPLATE does not
// copy: its ACL (pg_database.datacl -- migration 030 revokes TEMPORARY from
// PUBLIC there), its ALTER DATABASE settings (pg_db_role_setting), its owner
// and its COMMENT ON DATABASE.
// applyDatabaseLevelMigrationState re-applies what the migrations set today;
// a future migration that adds database-level state makes the copy differ
// from the template, and this test fails instead of every SetupDB test
// running on a database weaker than the one Migrate produces.
func TestTemplateCopyMatchesTheTemplate(t *testing.T) {
	pool := SetupDB(t)
	ctx := context.Background()
	var copyName string
	require.NoError(t, pool.QueryRow(ctx, "SELECT current_database()").Scan(&copyName))
	templateName := migrated.name
	require.NotEmpty(t, templateName)
	require.NotEqual(t, templateName, copyName)

	state := func(name string) (acl, settings, owner, comment string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT coalesce(d.datacl::text, ''),
			       coalesce((SELECT string_agg(s.setrole::text || ':' || s.setconfig::text, ';' ORDER BY s.setrole)
			                 FROM pg_db_role_setting s WHERE s.setdatabase = d.oid), ''),
			       d.datdba::regrole::text,
			       coalesce(pg_catalog.shobj_description(d.oid, 'pg_database'), '')
			FROM pg_database d WHERE d.datname = $1`, name).Scan(&acl, &settings, &owner, &comment))
		return acl, settings, owner, comment
	}
	templateACL, templateSettings, templateOwner, templateComment := state(templateName)
	copyACL, copySettings, copyOwner, copyComment := state(copyName)
	require.NotEmpty(t, templateACL, "the migrated template has the default (NULL) database ACL -- migration 030's "+
		"REVOKE TEMPORARY ON DATABASE no longer reaches it, so this comparison would not detect a missing re-apply")
	require.Equal(t, templateACL, copyACL, "database ACL of a SetupDB copy differs from the migrated template's")
	require.Equal(t, templateSettings, copySettings, "ALTER DATABASE settings of a SetupDB copy differ from the migrated template's")
	require.Equal(t, templateOwner, copyOwner, "owner of a SetupDB copy differs from the migrated template's")
	require.Equal(t, templateComment, copyComment, "COMMENT ON DATABASE of a SetupDB copy differs from the migrated template's")
}

// TestReclaimOrphans pins the orphan rule: every database and private role
// of a pid whose process lock nobody holds is dropped; those of a pid whose
// lock is held (a live process) are kept; the caller's own pid is reclaimed
// without a lock check (it holds its own lock and has created nothing yet);
// and a name outside the suite's patterns is never touched. The fake pids are
// far above any real pid on the machine.
func TestReclaimOrphans(t *testing.T) {
	base := baseConnection(t)
	ctx := context.Background()
	const orphanPID, livePID, ownPID = 2147480001, 2147480002, 2147480003

	maint, err := pgtestenv.MaintenanceURL(base)
	require.NoError(t, err)
	admin, err := pgx.Connect(ctx, maint)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })

	dbsOf := func(pid int) []string {
		return []string{pgtestenv.TemplateDatabaseName(pid), pgtestenv.DatabaseName(pid, 7)}
	}
	roleOf := func(pid int) string { return pgtestenv.DatabaseName(pid, 7) + "_owner" }
	// Matches no pattern: a role a ledger_test_<pid>_<n> prefix does not make
	// the suite's.
	stranger := pgtestenv.DatabaseName(orphanPID, 7) + "_admin"

	for _, pid := range []int{orphanPID, livePID, ownPID} {
		for _, db := range dbsOf(pid) {
			_, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{db}.Sanitize())
			require.NoError(t, err)
			t.Cleanup(func() {
				_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{db}.Sanitize()+" WITH (FORCE)")
			})
		}
	}
	for _, role := range []string{roleOf(orphanPID), roleOf(livePID), roleOf(ownPID), stranger} {
		_, err := admin.Exec(ctx, "CREATE ROLE "+pgx.Identifier{role}.Sanitize())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = admin.Exec(context.Background(), "DROP ROLE IF EXISTS "+pgx.Identifier{role}.Sanitize())
		})
	}

	for _, pid := range []int{livePID, ownPID} {
		holder, err := pgx.Connect(ctx, maint)
		require.NoError(t, err)
		t.Cleanup(func() { _ = holder.Close(context.Background()) })
		require.NoError(t, pgtestenv.HoldProcessLock(ctx, holder, pid))
	}

	dropped, err := pgtestenv.ReclaimOrphans(ctx, base, ownPID)
	require.NoError(t, err)

	dbExists := func(db string) bool {
		var ok bool
		require.NoError(t, admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", db).Scan(&ok))
		return ok
	}
	roleExists := func(role string) bool {
		var ok bool
		require.NoError(t, admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&ok))
		return ok
	}
	for _, pid := range []int{orphanPID, ownPID} {
		for _, db := range dbsOf(pid) {
			require.False(t, dbExists(db), "%s: a database of an exited process (or this process's leftover) must be reclaimed", db)
			require.Contains(t, dropped, db)
		}
		require.False(t, roleExists(roleOf(pid)), "%s: and so must its private role", roleOf(pid))
		require.Contains(t, dropped, roleOf(pid))
	}
	for _, db := range dbsOf(livePID) {
		require.True(t, dbExists(db), "%s: a database of a live process (process lock held) must be kept", db)
	}
	require.True(t, roleExists(roleOf(livePID)), "a private role of a live process must be kept")
	require.True(t, roleExists(stranger), "a name outside the suite's patterns must never be touched")
}
