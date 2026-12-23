package postgres_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// chargeInput is f.journalInput reversed: credit the holder's available
// classification, debit custodial -- the holder's spendable balance drops by
// amount. It is the charge journal a host posts next to Settle.
func chargeInput(f vbFixture, holder int64, key string, amount decimal.Decimal) core.JournalInput {
	in := f.journalInput(holder, key, amount)
	in.Entries[0].EntryType = core.EntryTypeCredit
	in.Entries[1].EntryType = core.EntryTypeDebit
	return in
}

// waitLockWaiter polls this test database's backends until one is blocked
// on a heavyweight lock of the given wait_event ("advisory" for
// pg_advisory_xact_lock, "transactionid" for a unique-index insert waiting on
// an uncommitted duplicate), or done delivers first. It returns true when a
// waiter was observed.
func waitLockWaiter(t *testing.T, pool *pgxpool.Pool, waitEvent string, done <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return false
		default:
		}
		var n int
		require.NoError(t, pool.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = $1`, waitEvent).Scan(&n))
		if n > 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no backend waited on a %q lock within 10s and the operation did not return", waitEvent)
	return false
}

// TestReserver_SettleStraddlingExpiryBlocksGatedReserve pins the fix for the
// 26-12-21 race audit's F1 (I-49): a Settle/SettlePartial whose transaction
// crosses the reservation's expires_at before the charge journal commits
// must not let a verified-balance-gated Reserve treat that reservation as
// released while the charge is still invisible.
//
// Timeline (R1 = 100, expires in 2s): tx A settles R1 before expiry, the
// clock passes expires_at, a gated Reserve for 100 starts on another
// connection, then tx A posts the charge and commits. Settle now takes the
// (holder, currency) balance locks before its expiry check, so the gated
// Reserve waits for tx A, sees the charge and refuses. Before the fix it ran
// straight through, reserved the same 100 again and left available at -100.
func TestReserver_SettleStraddlingExpiryBlocksGatedReserve(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		holder  int64
		charged int64
		settle  func(ctx context.Context, r *postgres.ReserverStore, uid string) error
	}{
		{
			name: "settle", holder: 97101, charged: 100,
			settle: func(ctx context.Context, r *postgres.ReserverStore, uid string) error {
				return r.Settle(ctx, core.SettleInput{ReservationUID: uid, Amount: decimal.NewFromInt(100), IdempotencyKey: postgrestest.UniqueKey("straddle-settle")})
			},
		},
		{
			name: "settle_partial", holder: 97102, charged: 60,
			settle: func(ctx context.Context, r *postgres.ReserverStore, uid string) error {
				return r.SettlePartial(ctx, core.SettlePartialInput{ReservationUID: uid, Amount: decimal.NewFromInt(60), IdempotencyKey: postgrestest.UniqueKey("straddle-settle-partial")})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := postgrestest.SetupDB(t)
			ctx := context.Background()
			f := setupVBFixture(t, pool, ctx)
			holder := tc.holder

			attestor, verifier := newTestAttestor(t, "ed25519-straddle-"+tc.name)
			ledgerStore := postgres.NewLedgerStore(pool).WithAuth(attestor)
			_, err := ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("straddle-fund"), decimal.NewFromInt(100)))
			require.NoError(t, err)
			reserver := postgres.NewReserverStore(pool, ledgerStore, postgres.NewVerifiedBalanceStore(pool, verifier))

			// Signed outside the transaction (financial.md), posted inside it.
			authorized, err := ledgerStore.Authorize(ctx, chargeInput(f, holder, postgrestest.UniqueKey("straddle-charge"), decimal.NewFromInt(tc.charged)))
			require.NoError(t, err)

			// Tx A: settle before expiry, the plain "Settle, then charge"
			// composition -- no LockForTemplates beforehand.
			//
			// The expiry has to pass on the real clock: tx A holds the row
			// from here on, and an expiry changed inside it would be invisible
			// to the gated Reserve. On a machine too slow to settle within the
			// TTL, start over with twice as long rather than fail.
			var (
				r1       *core.Reservation
				tx       pgx.Tx
				txLedger *postgres.LedgerStore
			)
			for ttl := 2 * time.Second; ; ttl *= 2 {
				r1, err = reserver.Reserve(ctx, core.ReserveInput{
					AccountHolder: holder, CurrencyUID: f.CurrencyUID, Amount: decimal.NewFromInt(100),
					IdempotencyKey: postgrestest.UniqueKey("straddle-r1"), ExpiresIn: ttl,
				})
				require.NoError(t, err)
				tx, err = pool.Begin(ctx)
				require.NoError(t, err)
				defer func() { _ = tx.Rollback(ctx) }()
				txLedger = ledgerStore.WithDB(tx)
				err = tc.settle(ctx, reserver.WithDB(tx, txLedger), r1.UID)
				if err == nil {
					break
				}
				require.NoError(t, tx.Rollback(ctx))
				var expired bool
				require.NoError(t, pool.QueryRow(ctx,
					"SELECT expires_at <= clock_timestamp() FROM reservations WHERE uid = $1::uuid", r1.UID).Scan(&expired))
				require.True(t, expired && ttl < time.Minute, "settle runs before expiry and must succeed (ttl %v): %v", ttl, err)
				require.NoError(t, reserver.Release(ctx, core.ReleaseInput{ReservationUID: r1.UID, IdempotencyKey: postgrestest.UniqueKey("straddle-retry")}))
			}

			time.Sleep(time.Until(r1.ExpiresAt) + 300*time.Millisecond)

			// Another connection: a gated Reserve for the full 100 (a withdrawal).
			done := make(chan struct{})
			var gatedErr error
			go func() {
				defer close(done)
				_, gatedErr = reserver.Reserve(ctx, core.ReserveInput{
					AccountHolder: holder, CurrencyUID: f.CurrencyUID, Amount: decimal.NewFromInt(100),
					IdempotencyKey: postgrestest.UniqueKey("straddle-r2"), ExpiresIn: 10 * time.Minute,
					RequireVerifiedBalance: true,
				})
			}()
			blocked := waitLockWaiter(t, pool, "advisory", done)

			_, err = txLedger.PostAuthorized(ctx, authorized)
			require.NoError(t, err)
			require.NoError(t, tx.Commit(ctx))
			<-done

			bd, err := ledgerStore.GetBalanceBreakdown(ctx, holder, f.CurrencyUID)
			require.NoError(t, err)
			t.Logf("gated reserve blocked=%v err=%v; available=%s locked=%s", blocked, gatedErr, bd.Available, bd.Locked)

			require.True(t, blocked, "the gated Reserve must wait for the settling transaction's balance lock")
			require.ErrorIs(t, gatedErr, core.ErrInsufficientBalance, "the gated Reserve must see the charge and refuse")
			require.False(t, bd.Available.IsNegative(), "available must not go negative: %s", bd.Available)
		})
	}
}

// TestReserver_SettleChargeVsDepositsLockOrder pins that every reservation
// operation joins the repository's one canonical lock order (idempotency ->
// sorted balance pairs -> reservation row). For each reservation, a "Settle
// then charge" transaction races a "Release then journal" transaction on the
// SAME reservation, plus a deposit on the same (holder, currency). Exactly
// one of Settle/Release wins (the loser gets ErrInvalidTransition); nothing
// may die as a deadlock victim (40P01 surfaces as core.ErrTransient). Were
// Settle to take the balance locks first while Release still took the row
// lock first, the two would invert against each other.
func TestReserver_SettleChargeVsDepositsLockOrder(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	f := setupVBFixture(t, pool, ctx)
	const holder int64 = 97103
	const rounds = 16

	ledgerStore := postgres.NewLedgerStore(pool)
	reserver := postgres.NewReserverStore(pool, ledgerStore, postgres.NewVerifiedBalanceStore(pool, nil))
	_, err := ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("order-fund"), decimal.NewFromInt(1000)))
	require.NoError(t, err)

	res := make([]*core.Reservation, rounds)
	for i := range rounds {
		res[i], err = reserver.Reserve(ctx, core.ReserveInput{AccountHolder: holder, CurrencyUID: f.CurrencyUID, Amount: decimal.NewFromInt(10),
			IdempotencyKey: postgrestest.UniqueKey("order-r"), ExpiresIn: time.Hour})
		require.NoError(t, err)
	}

	inTx := func(fn func(l *postgres.LedgerStore, r *postgres.ReserverStore) error) error {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		l := ledgerStore.WithDB(tx)
		if err := fn(l, reserver.WithDB(tx, l)); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}

	var wg sync.WaitGroup
	settleErrs := make([]error, rounds)
	releaseErrs := make([]error, rounds)
	depositErrs := make([]error, rounds)
	for i := range rounds {
		wg.Add(3)
		go func() {
			defer wg.Done()
			settleErrs[i] = inTx(func(l *postgres.LedgerStore, r *postgres.ReserverStore) error {
				if err := r.Settle(ctx, core.SettleInput{ReservationUID: res[i].UID, Amount: decimal.NewFromInt(10), IdempotencyKey: postgrestest.UniqueKey("order-settle")}); err != nil {
					return fmt.Errorf("settle: %w", err)
				}
				_, err := l.PostJournal(ctx, chargeInput(f, holder, postgrestest.UniqueKey("order-charge"), decimal.NewFromInt(10)))
				return err
			})
		}()
		go func() {
			defer wg.Done()
			releaseErrs[i] = inTx(func(l *postgres.LedgerStore, r *postgres.ReserverStore) error {
				if err := r.Release(ctx, core.ReleaseInput{ReservationUID: res[i].UID, IdempotencyKey: postgrestest.UniqueKey("order-release")}); err != nil {
					return fmt.Errorf("release: %w", err)
				}
				_, err := l.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("order-refund"), decimal.NewFromInt(1)))
				return err
			})
		}()
		go func() {
			defer wg.Done()
			_, depositErrs[i] = ledgerStore.PostJournal(ctx, f.journalInput(holder, postgrestest.UniqueKey("order-deposit"), decimal.NewFromInt(1)))
		}()
	}
	wg.Wait()

	settled, released := 0, 0
	for i := range rounds {
		require.NoError(t, depositErrs[i])
		require.NotErrorIs(t, settleErrs[i], core.ErrTransient, "settle round %d was a deadlock victim", i)
		require.NotErrorIs(t, releaseErrs[i], core.ErrTransient, "release round %d was a deadlock victim", i)
		switch {
		case settleErrs[i] == nil && releaseErrs[i] != nil:
			require.ErrorIs(t, releaseErrs[i], core.ErrInvalidTransition)
			settled++
		case releaseErrs[i] == nil && settleErrs[i] != nil:
			require.ErrorIs(t, settleErrs[i], core.ErrInvalidTransition)
			released++
		default:
			t.Fatalf("round %d: exactly one of settle/release must win: settle=%v release=%v", i, settleErrs[i], releaseErrs[i])
		}
	}

	bd, err := ledgerStore.GetBalanceBreakdown(ctx, holder, f.CurrencyUID)
	require.NoError(t, err)
	want := decimal.NewFromInt(int64(1000 + rounds + released - 10*settled))
	t.Logf("settled=%d released=%d available=%s locked=%s", settled, released, bd.Available, bd.Locked)
	require.True(t, bd.Locked.IsZero(), "locked=%s", bd.Locked)
	require.True(t, bd.Available.Equal(want), "available=%s want %s", bd.Available, want)
}
