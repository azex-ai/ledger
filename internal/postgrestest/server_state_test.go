package postgrestest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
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

// logRecorder is a testing.TB whose log lines the test reads back.
type logRecorder struct {
	testing.TB
	lines []string
}

func (r *logRecorder) Logf(format string, args ...any) {
	r.lines = append(r.lines, fmt.Sprintf(format, args...))
}

// TestLogServerStateHidesPasswords pins that the query logServerState runs
// uses loggedStatement: the test above passes even if it does not.
func TestLogServerStateHidesPasswords(t *testing.T) {
	pool := SetupDB(t)
	conn, err := pool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()

	const secret = "s3cret"
	running, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = conn.Exec(running, "SELECT pg_sleep(600) /* ALTER ROLE r PASSWORD '"+secret+"' */")
	}()
	defer func() { stop(); <-done }()

	// Only the ten oldest statements are logged, so on a busy server ours
	// takes a while to be among them.
	ours := fmt.Sprintf(" %d running ", conn.Conn().PgConn().PID())
	require.Eventually(t, func() bool {
		log := &logRecorder{TB: t}
		logServerState(log, pgtestenv.BaseURL())
		for _, line := range log.lines {
			if strings.Contains(line, ours) {
				assert.NotContains(t, line, secret)
				assert.Contains(t, line, "not shown")
				return true
			}
		}
		return false
	}, time.Minute, 50*time.Millisecond, "the running statement never appeared in the logged server state")
}
