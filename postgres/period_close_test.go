package postgres_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// I-15: before any period is closed, ActiveCloseLine is the zero Time and
// postings at any effective_at succeed.
func TestPeriodCloseStore_ActiveCloseLine_NeverClosed(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	store := postgres.NewPeriodCloseStore(pool)
	ctx := context.Background()

	line, err := store.ActiveCloseLine(ctx)
	require.NoError(t, err)
	assert.True(t, line.IsZero())
}

// I-15: closing a period rejects postings whose effective_at predates the
// close line, but a journal at or after the line still succeeds.
func TestLedgerStore_PostJournal_PeriodClosed_Rejected(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ledgerStore := postgres.NewLedgerStore(pool)
	periodStore := postgres.NewPeriodCloseStore(pool)
	ctx := context.Background()

	curID := postgrestest.SeedCurrency(t, pool, "USDT", "Tether USD")
	jtID := postgrestest.SeedJournalType(t, pool, "transfer", "Transfer")
	clsA := postgrestest.SeedClassification(t, pool, "wallet", "Wallet", "debit", false)
	clsB := postgrestest.SeedClassification(t, pool, "custodial", "Custodial", "credit", true)

	closeBefore := time.Now().Truncate(time.Microsecond).AddDate(0, 0, -5)
	_, err := periodStore.ClosePeriod(ctx, core.ClosePeriodInput{
		CloseBefore: closeBefore,
		Note:        "month-end close",
		ActorID:     1,
	})
	require.NoError(t, err)

	// Rejected: effective_at is before the close line.
	_, err = ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jtID,
		IdempotencyKey: postgrestest.UniqueKey("period-closed-rejected"),
		EffectiveAt:    closeBefore.AddDate(0, 0, -1),
		Entries: []core.EntryInput{
			{AccountHolder: 1, CurrencyUID: curID, ClassificationUID: clsA, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(10)},
			{AccountHolder: -1, CurrencyUID: curID, ClassificationUID: clsB, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(10)},
		},
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, core.ErrPeriodClosed), "got: %v", err)

	// Accepted: effective_at is in the open period (now).
	_, err = ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jtID,
		IdempotencyKey: postgrestest.UniqueKey("period-closed-accepted"),
		Entries: []core.EntryInput{
			{AccountHolder: 1, CurrencyUID: curID, ClassificationUID: clsA, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(10)},
			{AccountHolder: -1, CurrencyUID: curID, ClassificationUID: clsB, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(10)},
		},
	})
	require.NoError(t, err)
}

// I-15: reopening a period (appending a row with an earlier close_before)
// makes previously-rejected effective dates postable again — latest-row-wins,
// with full history retained (append-only).
func TestPeriodCloseStore_Reopen_LatestRowWins(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ledgerStore := postgres.NewLedgerStore(pool)
	periodStore := postgres.NewPeriodCloseStore(pool)
	ctx := context.Background()

	curID := postgrestest.SeedCurrency(t, pool, "USDT", "Tether USD")
	jtID := postgrestest.SeedJournalType(t, pool, "transfer", "Transfer")
	clsA := postgrestest.SeedClassification(t, pool, "wallet", "Wallet", "debit", false)
	clsB := postgrestest.SeedClassification(t, pool, "custodial", "Custodial", "credit", true)

	firstClose := time.Now().Truncate(time.Microsecond).AddDate(0, 0, -5)
	_, err := periodStore.ClosePeriod(ctx, core.ClosePeriodInput{CloseBefore: firstClose, ActorID: 1})
	require.NoError(t, err)

	backdated := firstClose.AddDate(0, 0, -2)

	_, err = ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jtID,
		IdempotencyKey: postgrestest.UniqueKey("reopen-before"),
		EffectiveAt:    backdated,
		Entries: []core.EntryInput{
			{AccountHolder: 1, CurrencyUID: curID, ClassificationUID: clsA, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(10)},
			{AccountHolder: -1, CurrencyUID: curID, ClassificationUID: clsB, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(10)},
		},
	})
	require.Error(t, err)
	require.True(t, errors.Is(err, core.ErrPeriodClosed))

	// Reopen: append a row with an earlier close_before.
	reopenedClose := backdated.AddDate(0, 0, -1)
	_, err = periodStore.ClosePeriod(ctx, core.ClosePeriodInput{CloseBefore: reopenedClose, Note: "reopen", ActorID: 1})
	require.NoError(t, err)

	activeLine, err := periodStore.ActiveCloseLine(ctx)
	require.NoError(t, err)
	assert.True(t, activeLine.Equal(reopenedClose))

	// Now the same effective_at succeeds.
	_, err = ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jtID,
		IdempotencyKey: postgrestest.UniqueKey("reopen-after"),
		EffectiveAt:    backdated,
		Entries: []core.EntryInput{
			{AccountHolder: 1, CurrencyUID: curID, ClassificationUID: clsA, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(10)},
			{AccountHolder: -1, CurrencyUID: curID, ClassificationUID: clsB, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(10)},
		},
	})
	require.NoError(t, err)

	// Full history retained (append-only): both rows are listed.
	history, err := periodStore.ListPeriodCloses(ctx, 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
}

// I-15: correcting a closed period is done by reversing at the current
// (open) date — the reversal must succeed even though the original journal's
// effective_at is before the close line.
func TestLedgerStore_ReverseJournal_AfterPeriodClose_PostsAtCurrentPeriod(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ledgerStore := postgres.NewLedgerStore(pool)
	periodStore := postgres.NewPeriodCloseStore(pool)
	ctx := context.Background()

	curID := postgrestest.SeedCurrency(t, pool, "USDT", "Tether USD")
	jtID := postgrestest.SeedJournalType(t, pool, "transfer", "Transfer")
	clsA := postgrestest.SeedClassification(t, pool, "wallet", "Wallet", "debit", false)
	clsB := postgrestest.SeedClassification(t, pool, "custodial", "Custodial", "credit", true)

	backdated := time.Now().Truncate(time.Microsecond).AddDate(0, 0, -10)
	original, err := ledgerStore.PostJournal(ctx, core.JournalInput{
		JournalTypeUID: jtID,
		IdempotencyKey: postgrestest.UniqueKey("close-then-reverse-original"),
		EffectiveAt:    backdated,
		Entries: []core.EntryInput{
			{AccountHolder: 1, CurrencyUID: curID, ClassificationUID: clsA, EntryType: core.EntryTypeDebit, Amount: decimal.NewFromInt(30)},
			{AccountHolder: -1, CurrencyUID: curID, ClassificationUID: clsB, EntryType: core.EntryTypeCredit, Amount: decimal.NewFromInt(30)},
		},
	})
	require.NoError(t, err)

	// Close the period covering the original posting.
	_, err = periodStore.ClosePeriod(ctx, core.ClosePeriodInput{
		CloseBefore: time.Now().Truncate(time.Microsecond).AddDate(0, 0, -1),
		ActorID:     1,
	})
	require.NoError(t, err)

	// The reversal's effective_at defaults to now (open period) so it must
	// succeed even though `original`'s effective_at is now behind the close line.
	reversal, err := ledgerStore.ReverseJournal(ctx, original.UID, "correction after close")
	require.NoError(t, err)
	assert.True(t, reversal.EffectiveAt.After(original.EffectiveAt))
}

// I-15 / I-59 (2026-12-21 race audit F2): the active close line is the one
// that COMMITTED last, not the one whose transaction STARTED last.
//
// Before the fix the line was chosen by `created_at DESC`, and created_at
// defaulted to now() -- the transaction start time. A ClosePeriod composed
// into a RunInTx that began earlier than a concurrent pool-mode close, but
// committed after it, therefore appended a line that never became active:
// the operator got a successful close back, and a backdated journal landing
// between the two lines was accepted. The exclusive period-close barrier
// serializes every close and is held until COMMIT, so `id` (assigned at
// INSERT, under the barrier) orders committed closes by commit order.
func TestPeriodCloseStore_ActiveLineFollowsCommitOrderNotTxStart(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	f := setupVBFixture(t, pool, ctx)
	const holder int64 = 97002
	closer := postgres.NewPeriodCloseStore(pool)
	ledgerStore := postgres.NewLedgerStore(pool)

	now := time.Now().UTC().Truncate(time.Microsecond)
	lineB := now.Add(-48 * time.Hour) // committed first
	lineA := now.Add(-24 * time.Hour) // committed last

	// Transaction A starts first (a RunInTx that does other work before
	// closing the period).
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var one int
	require.NoError(t, tx.QueryRow(ctx, "SELECT 1").Scan(&one))
	time.Sleep(50 * time.Millisecond)

	// B: pool-mode close, starts later, commits first.
	_, err = closer.ClosePeriod(ctx, core.ClosePeriodInput{CloseBefore: lineB, Note: "B"})
	require.NoError(t, err)

	// A: closes inside its transaction and commits last.
	_, err = closer.WithDB(tx).ClosePeriod(ctx, core.ClosePeriodInput{CloseBefore: lineA, Note: "A"})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))

	active, err := closer.ActiveCloseLine(ctx)
	require.NoError(t, err)
	assert.True(t, active.Equal(lineA), "the close that committed last must be active: want %s, got %s", lineA, active)

	history, err := closer.ListPeriodCloses(ctx, 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
	assert.Equal(t, "A", history[0].Note, "history is most-recently-committed first")

	// A posting dated between the two lines is behind the active line.
	in := f.journalInput(holder, postgrestest.UniqueKey("backdated-between-lines"), decimal.NewFromInt(1))
	in.EffectiveAt = now.Add(-36 * time.Hour)
	_, err = ledgerStore.PostJournal(ctx, in)
	require.ErrorIs(t, err, core.ErrPeriodClosed)
}

// Review of the F2 fix (2026-12-21, review-money-path B-3): migration 033
// switches the active close line from created_at order to id order. Rows
// written before the period-close barrier existed may disagree between the
// two, and then the switch would silently move the active line at deploy
// time. The migration refuses in that case, leaves nothing applied, and
// goes through once the operator appends the line they mean (newest under
// both orderings).
//
// Runs the real 033 up/down files against a migrated database: down to the
// pre-033 shape, seed the disagreement, then up.
func TestMigration033_RefusesWhenActiveCloseLineWouldChange(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupFreshDB(t) // runs a migration down and up again
	ctx := context.Background()

	up, err := os.ReadFile("sql/migrations/033_period_close_commit_order.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("sql/migrations/033_period_close_commit_order.down.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(down))
	require.NoError(t, err)

	insert := func(closeBefore, createdAt time.Time) {
		t.Helper()
		_, err := pool.Exec(ctx,
			`INSERT INTO period_closes (close_before, note, created_at, uid) VALUES ($1, 'm033', $2, gen_random_uuid())`,
			closeBefore, createdAt)
		require.NoError(t, err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// A pre-barrier overlap: the row with the lower id has the later
	// created_at. Old ordering picks Jan 10, new ordering picks Jan 20.
	insert(base.AddDate(0, 0, 9), base.AddDate(0, 1, 1))
	insert(base.AddDate(0, 0, 19), base.AddDate(0, 1, 0))

	_, err = pool.Exec(ctx, string(up))
	require.Error(t, err, "033 must refuse to move the active close line silently")
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "want a PostgreSQL error, got %v", err)
	assert.Contains(t, pgErr.Message, "would change the active period-close line")
	assert.Contains(t, pgErr.Hint, "ClosePeriod", "the refusal must say how to resolve it")

	// Nothing applied: the default is still now() and the dropped index is
	// still there.
	var def string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT pg_get_expr(d.adbin, d.adrelid)
		FROM pg_attrdef d JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		WHERE d.adrelid = 'public.period_closes'::regclass AND a.attname = 'created_at'`).Scan(&def))
	assert.Equal(t, "now()", def, "a refused 033 must leave the column default untouched")
	var idx int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE schemaname = 'public' AND indexname = 'idx_period_closes_created'`).Scan(&idx))
	assert.Equal(t, 1, idx, "a refused 033 must leave the index in place")

	// The documented resolution: append the intended line. It is newest
	// under both orderings, so the active line no longer changes.
	insert(base.AddDate(0, 0, 14), base.AddDate(0, 2, 0))
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err, "033 must apply once both orderings agree on the active line")

	store := postgres.NewPeriodCloseStore(pool)
	line, err := store.ActiveCloseLine(ctx)
	require.NoError(t, err)
	assert.True(t, line.Equal(base.AddDate(0, 0, 14)), "active line after 033: got %s", line)
}

// Equal close_before values under the two orderings are not a change in
// the active line, so 033 applies.
func TestMigration033_AppliesWhenOrderingsAgreeOnTheLine(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupFreshDB(t) // runs a migration down and up again
	ctx := context.Background()

	up, err := os.ReadFile("sql/migrations/033_period_close_commit_order.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("sql/migrations/033_period_close_commit_order.down.sql")
	require.NoError(t, err)
	_, err = pool.Exec(ctx, string(down))
	require.NoError(t, err)

	line := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	for _, createdAt := range []time.Time{
		time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
	} {
		_, err := pool.Exec(ctx,
			`INSERT INTO period_closes (close_before, note, created_at, uid) VALUES ($1, 'm033', $2, gen_random_uuid())`,
			line, createdAt)
		require.NoError(t, err)
	}
	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
}
