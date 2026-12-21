package postgres_test

import (
	"context"
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// A deadlock victim on the original journal's row lock (GetJournalForUpdateByUID,
// SELECT ... FOR UPDATE) must come back as core.ErrTransient, like every other
// lock-acquiring statement in the adapter (advisory balance locks, the
// idempotency lock, the booking row lock). Found while integrating the
// 2026-12-21 race fixes: TestReserver_ReleaseThenReverseJournal_DeadlocksWithConcurrentReversal
// failed under load when Postgres picked the host transaction -- the one
// waiting on the journal row -- as the victim, and its 40P01 arrived
// unclassified ("reverse journal: get journal: deadlock detected").
//
// The victim is made deterministic here: Postgres runs the deadlock check in
// the backend whose deadlock_timeout fires first, i.e. the one that started
// waiting first, and that backend aborts itself. The host starts waiting on
// the journal row first; the other session closes the cycle afterwards.
//
// Falsification: drop normalizeStoreError from the get-journal error path of
// the entry point under test; the ErrorIs assertion fails.
func TestJournalRowLock_DeadlockVictimIsTransient(t *testing.T) {
	const cycleLock = 8_861_224_021

	cases := []struct {
		name    string
		reverse func(ctx context.Context, l *postgres.LedgerStore, journalUID string) error
	}{
		{"ReverseJournal", func(ctx context.Context, l *postgres.LedgerStore, uid string) error {
			_, err := l.ReverseJournal(ctx, uid, "victim")
			return err
		}},
		{"ReverseJournalFraction", func(ctx context.Context, l *postgres.LedgerStore, uid string) error {
			_, err := l.ReverseJournalFraction(ctx, uid, 1, 2, "victim", postgrestest.UniqueKey("victim-fraction"))
			return err
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := setupComposeFixture(t, 97301+int64(i), "")
			ctx := context.Background()
			orig, err := c.ledger.PostJournal(ctx, c.vb.journalInput(c.holder, postgrestest.UniqueKey("victim-orig"), decimal.NewFromInt(7)))
			require.NoError(t, err)

			// Host: holds the cycle lock, then waits on the journal row.
			host, err := c.pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = host.Rollback(ctx) }()
			_, err = host.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(cycleLock))
			require.NoError(t, err)

			// Other: holds the journal row.
			other, err := c.pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = other.Rollback(ctx) }()
			_, err = other.Exec(ctx, "SELECT 1 FROM journals WHERE uid = $1 FOR UPDATE", orig.UID)
			require.NoError(t, err)

			done := make(chan struct{})
			var hostErr error
			go func() {
				defer close(done)
				hostErr = tc.reverse(ctx, c.ledger.WithDB(host), orig.UID)
			}()
			waitAnyLockWaiter(t, c.pool, done)

			// Other closes the cycle; the host has been waiting longer, so its
			// deadlock check fires first and it is the victim.
			otherDone := make(chan error, 1)
			go func() {
				_, err := other.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(cycleLock))
				otherDone <- err
			}()
			<-done
			// Release the host before asserting, so the other session's
			// goroutine is finished with its tx before any deferred Rollback.
			_ = host.Rollback(ctx)
			otherErr := <-otherDone
			require.Error(t, hostErr, "the host must be the deadlock victim")
			require.ErrorIs(t, hostErr, core.ErrTransient, "got %v", hostErr)
			require.NoError(t, otherErr, "the surviving session gets the lock once the victim rolls back")
		})
	}
}
