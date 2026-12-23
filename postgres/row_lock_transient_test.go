package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
)

// A deadlock victim on a blocking row lock (SELECT ... FOR UPDATE on the
// original journal, the booking or the reservation) must come back as
// core.ErrTransient, like every other lock-acquiring statement in the adapter
// (advisory balance locks, the idempotency lock, the event-linked booking
// lock). Found while integrating the 2026-12-21 race fixes: the A-1 compose
// tests (TestReserver_ReleaseThenReverseJournal_DeadlocksWithConcurrentReversal,
// TestReserver_SettleThenTransition_DeadlocksWithEventLinkedDeposit) failed
// under load whenever Postgres picked the transaction waiting on the row lock
// as the victim: its 40P01 arrived unclassified ("get journal: deadlock
// detected", "get booking ...: deadlock detected").
//
// The victim is made deterministic here. A waiting backend runs the deadlock
// check once, deadlock_timeout after it starts waiting, and aborts itself if
// it finds a cycle. So the other session waits first, with a timeout that
// never fires during the test, and the host's row lock closes the cycle: the
// host's check, whenever it runs, is the only one and always finds it.
//
// The host used to wait first and the other session closed the cycle a few
// milliseconds later, both on the default 1s. Their checks were then due
// almost together, and on a loaded machine the other session's often ran
// first and made it the victim, so the host's operation simply succeeded.
//
// Falsification: drop normalizeStoreError from the row-lock error path of the
// entry point under test; its ErrorIs assertion fails.
func TestRowLock_DeadlockVictimIsTransient(t *testing.T) {
	t.Parallel()
	const cycleLock = 8_861_224_021
	const class = "row_lock_transient"

	type target struct {
		lockSQL string // the other session's row lock
		uid     string
		op      func(ctx context.Context, host pgx.Tx) error
	}
	cases := []struct {
		name  string
		setup func(t *testing.T, ctx context.Context, c composeFixture) target
	}{
		{"ReverseJournal", func(t *testing.T, ctx context.Context, c composeFixture) target {
			orig, err := c.ledger.PostJournal(ctx, c.vb.journalInput(c.holder, postgrestest.UniqueKey("victim-orig"), decimal.NewFromInt(7)))
			require.NoError(t, err)
			return target{"SELECT 1 FROM journals WHERE uid = $1 FOR UPDATE", orig.UID, func(ctx context.Context, host pgx.Tx) error {
				_, err := c.ledger.WithDB(host).ReverseJournal(ctx, orig.UID, "victim")
				return err
			}}
		}},
		{"ReverseJournalFraction", func(t *testing.T, ctx context.Context, c composeFixture) target {
			orig, err := c.ledger.PostJournal(ctx, c.vb.journalInput(c.holder, postgrestest.UniqueKey("victim-orig"), decimal.NewFromInt(7)))
			require.NoError(t, err)
			return target{"SELECT 1 FROM journals WHERE uid = $1 FOR UPDATE", orig.UID, func(ctx context.Context, host pgx.Tx) error {
				_, err := c.ledger.WithDB(host).ReverseJournalFraction(ctx, orig.UID, 1, 2, "victim", postgrestest.UniqueKey("victim-fraction"))
				return err
			}}
		}},
		{"Transition", func(t *testing.T, ctx context.Context, c composeFixture) target {
			bookingUID := c.createBooking(t, ctx, class)
			return target{"SELECT 1 FROM bookings WHERE uid = $1 FOR UPDATE", bookingUID, func(ctx context.Context, host pgx.Tx) error {
				_, err := c.bookings.WithDB(host).Transition(ctx, core.TransitionInput{
					BookingUID: bookingUID, ToStatus: "confirmed", IdempotencyKey: postgrestest.UniqueKey("victim-transition"),
				})
				return err
			}}
		}},
		{"Settle", func(t *testing.T, ctx context.Context, c composeFixture) target {
			return target{"SELECT 1 FROM reservations WHERE uid = $1 FOR UPDATE", c.resUID, func(ctx context.Context, host pgx.Tx) error {
				return c.reserver.WithDB(host, c.ledger.WithDB(host)).Settle(ctx, c.settleInput())
			}}
		}},
		{"Release", func(t *testing.T, ctx context.Context, c composeFixture) target {
			return target{"SELECT 1 FROM reservations WHERE uid = $1 FOR UPDATE", c.resUID, func(ctx context.Context, host pgx.Tx) error {
				return c.reserver.WithDB(host, c.ledger.WithDB(host)).Release(ctx, core.ReleaseInput{
					ReservationUID: c.resUID, IdempotencyKey: postgrestest.UniqueKey("victim-release"),
				})
			}}
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := setupComposeFixture(t, 97301+int64(i), class)
			ctx := context.Background()
			tgt := tc.setup(t, ctx, c)

			// Host: holds the cycle lock.
			host, err := c.pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = host.Rollback(ctx) }()
			_, err = host.Exec(ctx, "SET LOCAL deadlock_timeout = '50ms'")
			require.NoError(t, err)
			_, err = host.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(cycleLock))
			require.NoError(t, err)

			// Other: holds the row, then waits on the cycle lock.
			other, err := c.pool.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = other.Rollback(ctx) }()
			_, err = other.Exec(ctx, "SET LOCAL deadlock_timeout = '10min'")
			require.NoError(t, err)
			_, err = other.Exec(ctx, tgt.lockSQL, tgt.uid)
			require.NoError(t, err)
			otherDone := make(chan struct{})
			var otherErr error
			go func() {
				defer close(otherDone)
				_, otherErr = other.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", int64(cycleLock))
			}()
			waitAnyLockWaiter(t, c.pool, otherDone)

			// The host's row lock closes the cycle.
			hostErr := tgt.op(ctx, host)
			// Release the host before asserting, so the other session's
			// goroutine is finished with its tx before any deferred Rollback.
			_ = host.Rollback(ctx)
			<-otherDone
			require.Error(t, hostErr, "the host must be the deadlock victim")
			require.ErrorIs(t, hostErr, core.ErrTransient, "got %v", hostErr)
			require.True(t, core.IsRetryable(hostErr))
			require.NoError(t, otherErr, "the surviving session gets the lock once the victim rolls back")
		})
	}
}
