package postgrestest

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

func TestLoggedStatementHidesPasswords(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: skipping PostgreSQL integration test")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, pgtestenv.BaseURL())
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	logged := func(statement string) (out string) {
		require.NoError(t, conn.QueryRow(ctx, "SELECT "+loggedStatement+" FROM (SELECT $1::text AS query) s", statement).Scan(&out))
		return out
	}

	const secret = "s3cret"
	for _, statement := range []string{
		"ALTER ROLE ledger_app WITH PASSWORD '" + secret + "'",
		"CREATE ROLE r LOGIN CREATEROLE PASSWORD '" + secret + "'",
		"create role r login password\n\t'" + secret + "'",
		"ALTER ROLE r ENCRYPTED PASSWORD E'it\\'s " + secret + "'",
		"ALTER ROLE r PASSWORD $x$" + secret + "$x$",
		"ALTER ROLE r PASSWORD '" + secret, // cut off by track_activity_query_size
		"DO $$ BEGIN EXECUTE 'ALTER ROLE r PASSWORD ' || quote_literal('" + secret + "'); END $$",
	} {
		require.NotContains(t, logged(statement), secret, statement)
	}

	require.Equal(t, "SELECT id FROM journals", logged("SELECT id\n\t\tFROM journals"))
	require.Len(t, logged("SELECT "+strings.Repeat("x", 500)), 120)
}
