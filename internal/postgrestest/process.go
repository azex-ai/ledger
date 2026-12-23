package postgrestest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/pgtestenv"
)

// session is this test process's one administrative connection, on the
// server's `postgres` database. It is deliberately never closed: the advisory
// locks it holds -- the run lock, the process lock, the locks on the shared
// databases this process is using and its connection slot -- must last as
// long as the process, and the server releases them when it exits, however it
// exits. Creating and dropping databases goes through it too, so a process
// needs no further administrative connections.
//
// No statement on it is ever cancelled: pgx closes a connection whose context
// ends mid-statement, which would silently release every lock, and a DROP
// DATABASE cancelled halfway leaves an invalid database behind.
type session struct {
	once sync.Once
	err  error

	mu   sync.Mutex // guards conn: a pgx.Conn serves one statement at a time
	conn *pgx.Conn

	slotMu sync.Mutex
	slots  map[string]*heldSlot // by top-level test
}

type heldSlot struct {
	number int32
	users  int // calls of acquireSlot whose test has not ended
}

var process session

func processSession(base string) (*session, error) {
	process.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		process.err = retryTooManyConnections(func() error {
			conn, err := pgtestenv.HoldRunLock(ctx, base)
			process.conn = conn
			return err
		})
		if process.err != nil {
			return
		}
		// While held, this process's databases are not orphans
		// (pgtestenv.ReclaimOrphanDatabases).
		lockCtx, lockCancel := context.WithTimeout(ctx, 10*time.Second)
		defer lockCancel()
		process.err = pgtestenv.HoldProcessLock(lockCtx, process.conn, os.Getpid())
	})
	return &process, process.err
}

func (s *session) Ping(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Ping(ctx)
}

func (s *session) exec(sql string, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.conn.Exec(context.Background(), sql, args...)
	return err
}

func (s *session) queryRow(sql string, args []any, dest ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.QueryRow(context.Background(), sql, args...).Scan(dest...)
}

func (s *session) queryNames(sql string, args ...any) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.conn.Query(context.Background(), sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *session) tryLock(namespace, key int32) (got bool, err error) {
	err = s.queryRow("SELECT pg_try_advisory_lock($1::int4, $2::int4)", []any{namespace, key}, &got)
	return got, err
}

// unlock fails when the lock is not held, which would mean it was lost while
// this process relied on it.
func (s *session) unlock(namespace, key int32) error {
	var held bool
	if err := s.queryRow("SELECT pg_advisory_unlock($1::int4, $2::int4)", []any{namespace, key}, &held); err != nil {
		return err
	}
	if !held {
		return fmt.Errorf("postgrestest: advisory lock (%d, %d) was not held", namespace, key)
	}
	return nil
}

// Connection budget. A test needs one of defaultMaxTests server-wide slots
// while it has a database, so however many packages, worktrees and parallel
// tests run at once, at most that many have test pools open, each pool at most
// maxPoolConns (a test's own role pools copy that setting). A process whose
// tests hold no slot has only its session. LEDGER_TEST_PG_MAX_TESTS overrides
// the number of slots.
const (
	defaultMaxTests  = 5 // x 8 connections = 40: with four full azex-server suites (40 each), 200 on the shared server
	maxTestsEnv      = "LEDGER_TEST_PG_MAX_TESTS"
	slotWait         = 10 * time.Minute
	lockPollInterval = 50 * time.Millisecond
)

func maxTests() (int32, error) {
	v := os.Getenv(maxTestsEnv)
	if v == "" {
		return defaultMaxTests, nil
	}
	n, err := strconv.ParseInt(v, 10, 32)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("postgrestest: %s=%q: want an integer >= 1", maxTestsEnv, v)
	}
	return int32(n), nil
}

// acquireSlot makes sure t's top-level test holds a connection slot until t
// ends. One slot covers all databases of a test and its subtests, so a test
// that sets up several never waits for a slot while it holds one.
func acquireSlot(t testing.TB, s *session) {
	t.Helper()
	limit, err := maxTests()
	require.NoError(t, err)
	owner, _, _ := strings.Cut(t.Name(), "/")
	for deadline := time.Now().Add(slotWait); ; time.Sleep(lockPollInterval) {
		got, err := s.tryAcquireSlot(owner, limit)
		require.NoError(t, err)
		if got {
			break
		}
		require.Falsef(t, time.Now().After(deadline), "postgrestest: all %d connection slots (%s) stayed busy for %s",
			limit, maxTestsEnv, slotWait)
	}
	t.Cleanup(func() {
		if err := s.releaseSlot(owner); err != nil {
			t.Errorf("release connection slot: %v", err)
		}
	})
}

func (s *session) tryAcquireSlot(owner string, limit int32) (bool, error) {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	if held := s.slots[owner]; held != nil {
		held.users++
		return true, nil
	}
	// Advisory locks are re-entrant within a session: the server would grant
	// this process a slot that another of its tests holds.
	taken := map[int32]bool{}
	for _, held := range s.slots {
		taken[held.number] = true
	}
	for number := int32(1); number <= limit; number++ {
		if taken[number] {
			continue
		}
		got, err := s.tryLock(pgtestenv.ProcessSlotLockNamespace, number)
		if err != nil {
			return false, fmt.Errorf("postgrestest: connection slot: %w", err)
		}
		if got {
			if s.slots == nil {
				s.slots = map[string]*heldSlot{}
			}
			s.slots[owner] = &heldSlot{number: number, users: 1}
			return true, nil
		}
	}
	return false, nil
}

func (s *session) releaseSlot(owner string) error {
	s.slotMu.Lock()
	defer s.slotMu.Unlock()
	held := s.slots[owner]
	held.users--
	if held.users > 0 {
		return nil
	}
	delete(s.slots, owner)
	return s.unlock(pgtestenv.ProcessSlotLockNamespace, held.number)
}

// retryTooManyConnections repeats connect while the server refuses it for
// lack of connection slots (53300): other projects share the server.
func retryTooManyConnections(connect func() error) error {
	deadline := time.Now().Add(time.Minute)
	for {
		err := connect()
		if pgCode(err) != "53300" || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func pgCode(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return pgErr.Code
	}
	return ""
}

// trace appends one line per database event (create, drop, reuse, changed)
// to the file named by LEDGER_TEST_DB_TRACE, when set. For measuring how many
// databases a run creates and finding the tests that change one's structure.
func trace(event, database, test string) {
	path := os.Getenv("LEDGER_TEST_DB_TRACE")
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "postgrestest: trace:", err)
		return
	}
	defer func() { _ = f.Close() }()
	if _, err := fmt.Fprintf(f, "%s %s %s\n", event, database, test); err != nil {
		fmt.Fprintln(os.Stderr, "postgrestest: trace:", err)
	}
}
