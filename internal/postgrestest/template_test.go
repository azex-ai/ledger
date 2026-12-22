package postgrestest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

// TestTemplateCopyMatchesTheTemplate pins a copy of the migrated template
// against the template itself, on the state that lives on the DATABASE object
// and that CREATE DATABASE ... TEMPLATE does not copy: its ACL
// (pg_database.datacl -- migration 030 revokes TEMPORARY from PUBLIC there),
// its ALTER DATABASE settings (pg_db_role_setting) and its owner. Its COMMENT
// ON DATABASE is checked when the template is built (tryBuildTemplate).
// applyDatabaseLevelMigrationState re-applies what the migrations set today;
// a future migration that adds database-level state makes the copy differ
// from the template, and this test fails instead of every SetupDB test
// running on a database weaker than the one Migrate produces.
func TestTemplateCopyMatchesTheTemplate(t *testing.T) {
	pool := SetupFreshDB(t)
	ctx := context.Background()
	var copyName string
	require.NoError(t, pool.QueryRow(ctx, "SELECT current_database()").Scan(&copyName))
	fp, err := prepareShared(baseConnection(t))
	require.NoError(t, err)
	templateName := pgtestenv.TemplatePrefix + fp

	state := func(name string) (acl, settings, owner string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT coalesce(d.datacl::text, ''),
			       coalesce((SELECT string_agg(s.setrole::text || ':' || s.setconfig::text, ';' ORDER BY s.setrole)
			                 FROM pg_db_role_setting s WHERE s.setdatabase = d.oid), ''),
			       d.datdba::regrole::text
			FROM pg_database d WHERE d.datname = $1`, name).Scan(&acl, &settings, &owner))
		return acl, settings, owner
	}
	templateACL, templateSettings, templateOwner := state(templateName)
	copyACL, copySettings, copyOwner := state(copyName)
	require.NotEmpty(t, templateACL, "the migrated template has the default (NULL) database ACL -- migration 030's "+
		"REVOKE TEMPORARY ON DATABASE no longer reaches it, so this comparison would not detect a missing re-apply")
	require.Equal(t, templateACL, copyACL, "database ACL of a copy differs from the migrated template's")
	require.Equal(t, templateSettings, copySettings, "ALTER DATABASE settings of a copy differ from the migrated template's")
	require.Equal(t, templateOwner, copyOwner, "owner of a copy differs from the migrated template's")
}
