package postgres_test

// Composed-transaction lock order around a reservation discharge (review
// item A-1 of the 26-12-21 money-path review).
//
// Settle / SettlePartial / FinalizeSettlement / Release take the balance
// locks on the reservation's (holder, currency) and (system, currency) pairs
// and hold them to commit (I-4, I-49). The repository's lock order is
//
//	booking row / original-journal row -> idempotency key -> sorted balance pairs -> reservation row
//
// so a transaction that discharges a reservation and only THEN takes a
// booking row lock (Booker.Transition) or an original-journal row lock
// (ReverseJournal / ReverseJournalFraction) runs that order backwards. These
// tests pin both halves of the documented rule:
//
//   - the backwards composition really can deadlock against an ordinary
//     concurrent call, PostgreSQL resolves it by aborting one transaction, and
//     the library reports that as core.ErrTransient -- retryable, nothing
//     committed on the losing side;
//   - the documented order (row-locking steps first, discharge after) does
//     not deadlock against the same concurrent call.
//
// The deadlock cannot be removed inside the library: the lock that inverts is
// taken by whatever the caller does after Settle returns, which Settle cannot
// see, and moving the booking / journal row lock after the balance locks
// everywhere else would invert the Event-Journal recipe (Transition, then
// PostJournal with EventID) that every deposit confirmation follows.

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/internal/testwait"
	"github.com/azex-ai/ledger/postgres"
)

type composeFixture struct {
	vb       vbFixture
	pool     *pgxpool.Pool
	ledger   *postgres.LedgerStore
	reserver *postgres.ReserverStore
	bookings *postgres.BookingStore
	holder   int64
	resUID   string
}

// setupComposeFixture funds holder with 1000, reserves 100 for it and returns
// the stores. bookingClass, when non-empty, also creates a classification
// whose lifecycle is pending -> {processing, confirmed}, processing ->
// {confirmed}.
func setupComposeFixture(t *testing.T, holder int64, bookingClass string) composeFixture {
	t.Helper()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	f := setupVBFixture(t, pool, ctx)

	ledgerStore := postgres.NewLedgerStore(pool)
	reserver := postgres.NewReserverStore(pool, ledgerStore, postgres.NewVerifiedBalanceStore(pool, nil))
	_, err := ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("compose-fund"), decimal.NewFromInt(1000)))
	require.NoError(t, err)
	r, err := reserver.Reserve(ctx, core.ReserveInput{
		AccountHolder: holder, CurrencyUID: f.CurrencyUID, Amount: decimal.NewFromInt(100),
		IdempotencyKey: postgrestest.UniqueKey("compose-r"), ExpiresIn: time.Hour,
	})
	require.NoError(t, err)

	if bookingClass != "" {
		_, err = postgres.NewClassificationStore(pool).CreateClassification(ctx, core.ClassificationInput{
			Code: bookingClass, Name: "Compose Lock Order", NormalSide: core.NormalSideCredit, IsSystem: true,
			Lifecycle: &core.Lifecycle{
				Initial:  "pending",
				Terminal: []core.Status{"confirmed"},
				Transitions: map[core.Status][]core.Status{
					"pending":    {"processing", "confirmed"},
					"processing": {"confirmed"},
				},
			},
		})
		require.NoError(t, err)
	}
	return composeFixture{vb: f, pool: pool, ledger: ledgerStore, reserver: reserver,
		bookings: postgres.NewBookingStore(pool), holder: holder, resUID: r.UID}
}

// waitAnyLockWaiter is waitLockWaiter for any heavyweight-lock wait_event
// (a row lock waits on "transactionid" or "tuple", an advisory lock on
// "advisory").
func waitAnyLockWaiter(t *testing.T, pool *pgxpool.Pool, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(testwait.Guard)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			t.Fatal("the concurrent operation returned before it was observed waiting on a lock")
		default:
		}
		var n int
		require.NoError(t, pool.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n))
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no backend waited on a lock within %v", testwait.Guard)
}

func (c composeFixture) settleInput() core.SettleInput {
	return core.SettleInput{ReservationUID: c.resUID, Amount: decimal.NewFromInt(100), IdempotencyKey: postgrestest.UniqueKey("compose-settle")}
}

// eventLinkedDeposit is the "webhook" side: the Event-Journal recipe, a
// Transition and a journal linked to its event, in one transaction. It
// takes the booking row first, then the holder's balance locks.
func (c composeFixture) eventLinkedDepositTx(ctx context.Context, tx pgx.Tx, bookingUID string, onTransitioned func()) error {
	evt, err := c.bookings.WithDB(tx).Transition(ctx, core.TransitionInput{
		BookingUID: bookingUID, ToStatus: "processing", IdempotencyKey: postgrestest.UniqueKey("compose-webhook-transition"),
	})
	if err != nil {
		return err
	}
	if onTransitioned != nil {
		onTransitioned()
	}
	in := c.vb.journalInput(c.holder, postgrestest.UniqueKey("compose-webhook-post"), decimal.NewFromInt(5))
	in.EventUID = evt.UID
	_, err = c.ledger.WithDB(tx).PostJournal(ctx, in)
	return err
}

func (c composeFixture) createBooking(t *testing.T, ctx context.Context, class string) string {
	t.Helper()
	b, err := c.bookings.CreateBooking(ctx, core.CreateBookingInput{
		ClassificationCode: class, AccountHolder: c.holder, CurrencyUID: c.vb.CurrencyUID,
		Amount: decimal.NewFromInt(5), IdempotencyKey: postgrestest.UniqueKey("compose-booking"), ChannelName: "test",
	})
	require.NoError(t, err)
	return b.UID
}

// TestReserver_SettleThenTransition_DeadlocksWithEventLinkedDeposit pins the
// hazard half of A-1. Timeline:
//
//	T1 (host):    Settle(R)                       holds bal(-h), bal(h), R row
//	T2 (webhook): Transition(B)                   holds B row
//	T2:           PostJournal(EventUID of B)      waits bal(h)        <- held by T1
//	T1:           Transition(B)                   waits B row         <- held by T2
//
// PostgreSQL aborts one of them with 40P01, which the library surfaces as
// core.ErrTransient. The other commits. Before the F1 fix (372b223) Settle
// held only the R row, T2 was never blocked and nothing deadlocked.
func TestReserver_SettleThenTransition_DeadlocksWithEventLinkedDeposit(t *testing.T) {
	t.Parallel()
	const class = "compose_settle_then_transition"
	c := setupComposeFixture(t, 97201, class)
	ctx := context.Background()
	bookingUID := c.createBooking(t, ctx, class)

	t1, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t1.Rollback(ctx) }()
	l1 := c.ledger.WithDB(t1)
	require.NoError(t, c.reserver.WithDB(t1, l1).Settle(ctx, c.settleInput()))

	t2, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t2.Rollback(ctx) }()

	transitioned := make(chan struct{})
	done := make(chan struct{})
	var t2Err error
	go func() {
		defer close(done)
		t2Err = c.eventLinkedDepositTx(ctx, t2, bookingUID, func() { close(transitioned) })
		if t2Err == nil {
			t2Err = t2.Commit(ctx)
		}
	}()
	<-transitioned
	waitAnyLockWaiter(t, c.pool, done) // T2's PostJournal waits on T1's balance lock

	_, t1Err := c.bookings.WithDB(t1).Transition(ctx, core.TransitionInput{
		BookingUID: bookingUID, ToStatus: "confirmed", IdempotencyKey: postgrestest.UniqueKey("compose-host-transition"),
	})
	if t1Err == nil {
		t1Err = t1.Commit(ctx)
	} else {
		_ = t1.Rollback(ctx)
	}
	<-done
	t.Logf("host(Settle->Transition) err=%v; webhook(Transition->PostJournal) err=%v", t1Err, t2Err)

	var victim error
	switch {
	case t1Err != nil && t2Err == nil:
		victim = t1Err
	case t2Err != nil && t1Err == nil:
		victim = t2Err
	default:
		t.Fatalf("expected exactly one deadlock victim: host=%v webhook=%v", t1Err, t2Err)
	}
	require.ErrorIs(t, victim, core.ErrTransient, "the deadlock must surface as core.ErrTransient")
	require.True(t, core.IsRetryable(victim))

	// Nothing of the victim survived: locked is 0 if the host won (settled),
	// 100 if the webhook won (reservation untouched).
	bd, err := c.ledger.GetBalanceBreakdown(ctx, c.holder, c.vb.CurrencyUID)
	require.NoError(t, err)
	if t1Err == nil {
		require.True(t, bd.Locked.IsZero(), "host won: locked=%s", bd.Locked)
	} else {
		require.True(t, bd.Locked.Equal(decimal.NewFromInt(100)), "webhook won: locked=%s", bd.Locked)
	}
}

// TestReserver_TransitionThenSettle_NoDeadlockWithEventLinkedDeposit pins the
// documented order: the host takes the booking row (Transition) before it
// discharges the reservation. The concurrent webhook then queues on the
// booking row while holding nothing else, and both commit.
func TestReserver_TransitionThenSettle_NoDeadlockWithEventLinkedDeposit(t *testing.T) {
	t.Parallel()
	const class = "compose_transition_then_settle"
	c := setupComposeFixture(t, 97202, class)
	ctx := context.Background()
	bookingUID := c.createBooking(t, ctx, class)

	t1, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t1.Rollback(ctx) }()
	l1 := c.ledger.WithDB(t1)
	_, err = c.bookings.WithDB(t1).Transition(ctx, core.TransitionInput{
		BookingUID: bookingUID, ToStatus: "processing", IdempotencyKey: postgrestest.UniqueKey("compose-host-transition"),
	})
	require.NoError(t, err)

	t2, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t2.Rollback(ctx) }()
	done := make(chan struct{})
	var t2Err error
	go func() {
		defer close(done)
		// processing -> confirmed: legal once the host has committed.
		evt, err := c.bookings.WithDB(t2).Transition(ctx, core.TransitionInput{
			BookingUID: bookingUID, ToStatus: "confirmed", IdempotencyKey: postgrestest.UniqueKey("compose-webhook-transition"),
		})
		if err != nil {
			t2Err = err
			return
		}
		in := c.vb.journalInput(c.holder, postgrestest.UniqueKey("compose-webhook-post"), decimal.NewFromInt(5))
		in.EventUID = evt.UID
		if _, err := c.ledger.WithDB(t2).PostJournal(ctx, in); err != nil {
			t2Err = err
			return
		}
		t2Err = t2.Commit(ctx)
	}()
	waitAnyLockWaiter(t, c.pool, done) // the webhook queues on the booking row

	require.NoError(t, c.reserver.WithDB(t1, l1).Settle(ctx, c.settleInput()))
	_, err = l1.PostJournal(ctx, chargeInput(c.vb, c.holder, postgrestest.UniqueKey("compose-charge"), decimal.NewFromInt(100)))
	require.NoError(t, err)
	require.NoError(t, t1.Commit(ctx))
	<-done
	require.NoError(t, t2Err, "the webhook must serialize behind the booking row, not deadlock")

	bd, err := c.ledger.GetBalanceBreakdown(ctx, c.holder, c.vb.CurrencyUID)
	require.NoError(t, err)
	require.True(t, bd.Locked.IsZero(), "locked=%s", bd.Locked)
	require.True(t, bd.Available.Equal(decimal.NewFromInt(1000-100+5)), "available=%s", bd.Available)
}

// TestReserver_ReleaseThenReverseJournal_DeadlocksWithConcurrentReversal pins
// the second shape the A-1 rule names: a discharge followed by
// ReverseJournal in the same transaction, against a concurrent pool-mode
// reversal of the same journal (journal row -> idempotency -> balance).
func TestReserver_ReleaseThenReverseJournal_DeadlocksWithConcurrentReversal(t *testing.T) {
	t.Parallel()
	c := setupComposeFixture(t, 97203, "")
	ctx := context.Background()
	orig, err := c.ledger.PostJournal(ctx, c.vb.journalInput(c.holder, postgrestest.UniqueKey("compose-orig"), decimal.NewFromInt(7)))
	require.NoError(t, err)

	t1, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t1.Rollback(ctx) }()
	l1 := c.ledger.WithDB(t1)
	require.NoError(t, c.reserver.WithDB(t1, l1).Release(ctx, core.ReleaseInput{ReservationUID: c.resUID, IdempotencyKey: postgrestest.UniqueKey("compose-release")}))

	// T2 takes the original journal's row lock, then waits on T1's balance
	// lock.
	t2, err := c.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = t2.Rollback(ctx) }()
	done := make(chan struct{})
	var t2Err error
	go func() {
		defer close(done)
		_, t2Err = c.ledger.WithDB(t2).ReverseJournal(ctx, orig.UID, "compose-concurrent")
		if t2Err == nil {
			t2Err = t2.Commit(ctx)
		}
	}()
	waitAnyLockWaiter(t, c.pool, done)

	_, t1Err := l1.ReverseJournal(ctx, orig.UID, "compose-host")
	if t1Err == nil {
		t1Err = t1.Commit(ctx)
	} else {
		_ = t1.Rollback(ctx)
	}
	<-done
	t.Logf("host(Release->ReverseJournal) err=%v; concurrent reversal err=%v", t1Err, t2Err)

	victims := 0
	for _, e := range []error{t1Err, t2Err} {
		if e != nil {
			require.ErrorIs(t, e, core.ErrTransient)
			victims++
		}
	}
	require.Equal(t, 1, victims, "exactly one deadlock victim")
}
