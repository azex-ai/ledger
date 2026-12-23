package postgres_test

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
	"github.com/azex-ai/ledger/postgres"
)

// These tests pin the fix for the 26-12-21 race audit's F6. The idempotency
// advisory lock normally serializes same-key writers, so InsertJournal /
// InsertReservation only meet a duplicate key when a writer bypassed that
// lock. That writer is simulated here with a direct-SQL insert held
// uncommitted in its own transaction: the store passes its locked recheck
// (the row is not visible yet), then its INSERT waits on the unique index
// until the writer commits. The store must then resolve the key like any
// other replay -- same payload returns the existing row, a different payload
// is core.ErrConflict. Before the fix the INSERT raised 23505, which aborted
// the transaction, and the recheck that followed in that same transaction
// failed with 25P02 (current transaction is aborted) instead.

// beginRawJournal inserts a balanced two-entry journal for key directly via
// SQL in an open transaction, matching f.journalInput(holder, key, amount)
// field for field, and returns the (uncommitted) transaction and the uid.
func beginRawJournal(t *testing.T, pool *pgxpool.Pool, ctx context.Context, f vbFixture, holder int64, key string, amount string) (pgx.Tx, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })

	var journalID int64
	var journalUID string
	var effectiveAt time.Time
	require.NoError(t, tx.QueryRow(ctx, `
		INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, uid, auth_digest, auth_signature, auth_key_id)
		VALUES ($1, $2, $3::numeric, $3::numeric, '{}'::jsonb, $4, 'verified-balance-pin-test', now(), gen_random_uuid(), ''::bytea, ''::bytea, '')
		RETURNING id, uid, effective_at
	`, f.journalTypeID, key, amount, holder).Scan(&journalID, &journalUID, &effectiveAt))
	_, err = tx.Exec(ctx, `
		INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, effective_at, created_at)
		VALUES ($1, $2, $3, $4, 'debit', $5::numeric, $6, now())
	`, journalID, holder, f.currencyID, f.availableID, amount, effectiveAt)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `
		INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, effective_at, created_at)
		VALUES ($1, $2, $3, $4, 'credit', $5::numeric, $6, now())
	`, journalID, core.SystemAccountHolder(holder), f.currencyID, f.custodialID, amount, effectiveAt)
	require.NoError(t, err)
	return tx, journalUID
}

func TestPostJournal_InsertConflictWithLockBypassingWriterResolvesIdempotently(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		holder  int64
		posted  int64 // amount the store is asked to post; the raw row has 100
		wantErr error
	}{
		{name: "same_payload_replays", holder: 97201, posted: 100},
		{name: "different_payload_conflicts", holder: 97202, posted: 50, wantErr: core.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := postgrestest.SetupDB(t)
			ctx := context.Background()
			f := setupVBFixture(t, pool, ctx)
			store := postgres.NewLedgerStore(pool)
			key := postgrestest.UniqueKey("insert-conflict-journal")

			rawTx, rawUID := beginRawJournal(t, pool, ctx, f, tc.holder, key, "100")

			done := make(chan struct{})
			var got *core.Journal
			var postErr error
			go func() {
				defer close(done)
				got, postErr = store.PostJournal(ctx, f.journalInput(tc.holder, key, decimal.NewFromInt(tc.posted)))
			}()
			require.True(t, waitLockWaiter(t, pool, "transactionid", done), "PostJournal must reach the INSERT and wait on the uncommitted duplicate")
			require.NoError(t, rawTx.Commit(ctx))
			<-done

			t.Logf("post err=%v", postErr)
			if tc.wantErr != nil {
				require.ErrorIs(t, postErr, tc.wantErr)
				return
			}
			require.NoError(t, postErr)
			require.Equal(t, rawUID, got.UID, "same key + same payload must return the existing journal")
		})
	}
}

func TestReserve_InsertConflictWithLockBypassingWriterResolvesIdempotently(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		holder  int64
		amount  int64 // the raw row reserves 30
		wantErr error
	}{
		{name: "same_payload_replays", holder: 97211, amount: 30},
		{name: "different_payload_conflicts", holder: 97212, amount: 40, wantErr: core.ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := postgrestest.SetupDB(t)
			ctx := context.Background()
			f := setupVBFixture(t, pool, ctx)
			ledgerStore := postgres.NewLedgerStore(pool)
			reserver := postgres.NewReserverStore(pool, ledgerStore, postgres.NewVerifiedBalanceStore(pool, nil))
			_, err := ledgerStore.PostJournal(ctx, f.journalInput(tc.holder, postgrestest.UniqueKey("insert-conflict-fund"), decimal.NewFromInt(100)))
			require.NoError(t, err)
			key := postgrestest.UniqueKey("insert-conflict-reservation")

			rawTx, err := pool.Begin(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = rawTx.Rollback(context.Background()) })
			var rawUID string
			require.NoError(t, rawTx.QueryRow(ctx, `
				INSERT INTO reservations (account_holder, currency_id, reserved_amount, idempotency_key, expires_at, uid, created_at, updated_at)
				VALUES ($1, $2, 30, $3, now() + interval '1 hour', gen_random_uuid(), now(), now())
				RETURNING uid
			`, tc.holder, f.currencyID, key).Scan(&rawUID))

			done := make(chan struct{})
			var got *core.Reservation
			var reserveErr error
			go func() {
				defer close(done)
				got, reserveErr = reserver.Reserve(ctx, core.ReserveInput{
					AccountHolder: tc.holder, CurrencyUID: f.CurrencyUID, Amount: decimal.NewFromInt(tc.amount),
					IdempotencyKey: key, ExpiresIn: time.Hour,
				})
			}()
			require.True(t, waitLockWaiter(t, pool, "transactionid", done), "Reserve must reach the INSERT and wait on the uncommitted duplicate")
			require.NoError(t, rawTx.Commit(ctx))
			<-done

			t.Logf("reserve err=%v", reserveErr)
			if tc.wantErr != nil {
				require.ErrorIs(t, reserveErr, tc.wantErr)
				return
			}
			require.NoError(t, reserveErr)
			require.Equal(t, rawUID, got.UID, "same key + same payload must return the existing reservation")
		})
	}
}
