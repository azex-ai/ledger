package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

// Pins for C-M7 (2026-09-02 audit, tamper-evident.md M-7): NUMERIC accepts
// 'NaN', and none of this schema's amount guards rejected it, because on
// numeric NaN = NaN is TRUE and NaN sorts above every finite value -- so
// both CHECK (x > 0) and a self-equality check pass. One such row panicked
// postgres.mustNumericToDecimal, which sits on the read path of
// service.VerifyLedger's journal sampling, the reconcile suite, and every
// journal read: a single INSERT turned the verification side off.
//
// Two independent defences, one pin each:
//   - migration 018's CHECK constraints (the durable fix -- the value never
//     gets in);
//   - the read paths in postgres/convert.go propagating an error instead of
//     panicking (so a row that predates the constraint, or arrives through
//     some path nobody predicted, degrades to a failed request rather than a
//     dead worker process).

// TestJournals_RejectsNaNTotals pins migration 018 on journals.
func TestJournals_RejectsNaNTotals(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	fx := seedNaNFixture(t, ctx, pool)
	journalTypeID := fx.journalTypeID

	insert := func(total string) error {
		_, err := pool.Exec(ctx, `
			INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, uid)
			VALUES ($1, $2, $3::numeric, $3::numeric, '{}'::jsonb, 0, 'nan-pin', now(), gen_random_uuid())
		`, journalTypeID, postgrestest.UniqueKey("nan-pin"), total)
		return err
	}

	require.NoError(t, insert("1"), "control: a finite total must be accepted")

	err := insert("NaN")
	require.Error(t, err, "a NaN total_debit/total_credit must be rejected by the database")
	require.Contains(t, strings.ToLower(err.Error()), "not_nan",
		"the rejection must come from migration 018's CHECK constraint, not from something incidental: %v", err)
}

// TestNaNConstraintsExistWithTheRightDefinition is m-7 (W3 adversarial
// review of the gates): TestJournalEntries_RejectsNaNAmount below does go red
// when migration 018's CHECK is replaced by CHECK (true) -- but not because
// it notices the CHECK is gone. The balance trigger refuses the single-entry
// insert first (SQLSTATE 23514, "unbalanced entries by currency"), and the
// pin fails only because that message does not contain "not_nan". It is
// therefore a pin on two mechanisms at once that cannot say which one broke,
// and it would keep passing if the trigger were ever what got weakened.
//
// This asserts the constraint itself: present, on the parent AND on every
// partition, and with a definition that actually tests for NaN. CHECK (true)
// under the same name is red here.
func TestNaNConstraintsExistWithTheRightDefinition(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	// (table, constraint, column) triples migration 018 declares. Partitions
	// are derived from the catalogue, not listed.
	want := []struct{ table, constraint, column string }{
		{"journals", "chk_journals_total_debit_not_nan", "total_debit"},
		{"journals", "chk_journals_total_credit_not_nan", "total_credit"},
		{"journal_entries", "chk_journal_entries_amount_not_nan", "amount"},
		{"balance_checkpoints", "chk_balance_checkpoints_balance_not_nan", "balance"},
		{"reservations", "chk_reservations_reserved_amount_not_nan", "reserved_amount"},
		{"bookings", "chk_bookings_amount_not_nan", "amount"},
	}

	for _, w := range want {
		var def string
		err := pool.QueryRow(ctx, `
			SELECT pg_get_constraintdef(con.oid)
			FROM pg_constraint con
			JOIN pg_class c ON c.oid = con.conrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = 'public' AND c.relname = $1 AND con.conname = $2 AND con.contype = 'c'
		`, w.table, w.constraint).Scan(&def)
		require.NoErrorf(t, err, "%s.%s is missing: migration 018 declares it, and without it a NaN amount reaches the read path that panics on it", w.table, w.constraint)
		low := strings.ToLower(def)
		require.Containsf(t, low, "nan", "%s is defined as %q -- it no longer tests for NaN (CHECK (true) under the same name satisfies a name-only check)", w.constraint, def)
		require.Containsf(t, low, strings.ToLower(w.column), "%s is defined as %q -- it no longer references %s", w.constraint, def, w.column)
	}

	// journal_entries is partitioned: a constraint on the parent only helps
	// if it reached every partition, including the ones the partition job
	// creates at runtime.
	rows, err := pool.Query(ctx, `
		SELECT c.relname,
		       EXISTS (
		         SELECT 1 FROM pg_constraint con
		         WHERE con.conrelid = c.oid AND con.contype = 'c'
		           AND pg_get_constraintdef(con.oid) ILIKE '%nan%'
		       )
		FROM pg_class c
		JOIN pg_inherits i ON i.inhrelid = c.oid
		JOIN pg_class parent ON parent.oid = i.inhparent
		WHERE parent.relname = 'journal_entries'
		ORDER BY 1
	`)
	require.NoError(t, err)
	defer rows.Close()
	partitions := 0
	for rows.Next() {
		var name string
		var has bool
		require.NoError(t, rows.Scan(&name, &has))
		partitions++
		require.Truef(t, has, "partition %s carries no NaN check: the parent's constraint did not reach it", name)
	}
	require.NoError(t, rows.Err())
	require.Positive(t, partitions, "sanity: journal_entries must have partitions, or this half checked nothing")
}

// TestJournalEntries_RejectsNaNAmount pins migration 018 on the PARTITIONED
// table: the constraint is declared on the parent, so it has to reach every
// existing partition (and the ones the worker's partition job creates later).
//
// Read together with TestNaNConstraintsExistWithTheRightDefinition above,
// which is what distinguishes "the CHECK is gone" from "something else
// refused the insert" (m-7).
func TestJournalEntries_RejectsNaNAmount(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	fx := seedNaNFixture(t, ctx, pool)

	var journalID int64
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, uid)
		VALUES ($1, $2, 1::numeric, 1::numeric, '{}'::jsonb, 0, 'nan-pin', now(), gen_random_uuid())
		RETURNING id
	`, fx.journalTypeID, postgrestest.UniqueKey("nan-entry-pin")).Scan(&journalID))

	_, err := pool.Exec(ctx, `
		INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, effective_at, created_at)
		VALUES ($1, 7701, $2, $3, 'debit', 'NaN'::numeric, now(), now())
	`, journalID, fx.currencyID, fx.classificationID)
	require.Error(t, err, "a NaN entry amount must be rejected")
	require.Contains(t, strings.ToLower(err.Error()), "not_nan", "%v", err)
}

// TestReservationsAndBookings_RejectNaNAmounts pins the sibling columns the
// same shape reaches (A's hand-off list: reservations, bookings,
// account_policies). Migration 018 covers every NUMERIC column in the
// schema; these are the three an application credential can write directly.
func TestReservationsAndBookings_RejectNaNAmounts(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	fx := seedNaNFixture(t, ctx, pool)

	_, err := pool.Exec(ctx, `
		INSERT INTO reservations (uid, account_holder, currency_id, reserved_amount, status, idempotency_key, expires_at)
		VALUES (gen_random_uuid(), 7702, $1, 'NaN'::numeric, 'active', $2, now() + interval '1 hour')
	`, fx.currencyID, postgrestest.UniqueKey("nan-reservation"))
	require.Error(t, err, "a NaN reserved_amount must be rejected")
	require.Contains(t, strings.ToLower(err.Error()), "not_nan", "%v", err)

	_, err = pool.Exec(ctx, `
		INSERT INTO bookings (uid, classification_id, account_holder, currency_id, amount, status, idempotency_key)
		VALUES (gen_random_uuid(), $1, 7703, $2, 'NaN'::numeric, 'pending', $3)
	`, fx.classificationID, fx.currencyID, postgrestest.UniqueKey("nan-booking"))
	require.Error(t, err, "a NaN booking amount must be rejected")
	require.Contains(t, strings.ToLower(err.Error()), "not_nan", "%v", err)

	_, err = pool.Exec(ctx, `
		INSERT INTO account_policies (uid, account_holder, currency_id, classification_id, status, min_balance, enforce_min_balance)
		VALUES (gen_random_uuid(), 7704, $1, $2, 'active', 'NaN'::numeric, true)
	`, fx.currencyID, fx.classificationID)
	require.Error(t, err, "a NaN min_balance must be rejected")
	require.Contains(t, strings.ToLower(err.Error()), "not_nan", "%v", err)
}

// TestJournalRead_NaNAmountIsAnErrorNotAPanic pins the READ-side half. The
// constraint is dropped for the length of this test (as an owner would to
// simulate a row that predates it) so a NaN row can exist at all; reading it
// must produce an error, never take the process down.
//
// The route is the ordinary consumer read path -- ledger.Service's query
// store, the same one service.VerifyLedger's journal sampling uses -- not a
// direct call to the converter.
func TestJournalRead_NaNAmountIsAnErrorNotAPanic(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupFreshDB(t) // drops check constraints
	ctx := context.Background()
	fx := seedNaNFixture(t, ctx, pool)

	// Dropped, not restored: postgrestest.SetupDB gives this test its own
	// database, which is discarded afterwards. Restoring the constraint is
	// impossible anyway while the NaN row exists -- journals is append-only,
	// so the row cannot be deleted, which is itself a useful reminder of why
	// the constraint has to be there BEFORE the row is.
	for _, name := range []string{"chk_journals_total_debit_not_nan", "chk_journals_total_credit_not_nan"} {
		_, err := pool.Exec(ctx, fmt.Sprintf("ALTER TABLE journals DROP CONSTRAINT %s", name))
		require.NoError(t, err)
	}

	// NaN in BOTH totals, which is what makes this row possible at all: the
	// pre-existing chk_journal_balance requires total_debit = total_credit,
	// and on numeric NaN = NaN is TRUE. The row satisfies every guard the
	// schema had before migration 018 -- balance check included.
	var uid string
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, uid)
		VALUES ($1, $2, 'NaN'::numeric, 'NaN'::numeric, '{}'::jsonb, 0, 'nan-read-pin', now(), gen_random_uuid())
		RETURNING uid
	`, fx.journalTypeID, postgrestest.UniqueKey("nan-read")).Scan(&uid))

	queries := postgres.NewQueryStore(pool)

	// Before the fix this call panicked inside mustNumericToDecimal, taking
	// down whatever goroutine was reading -- in production, the worker.
	_, _, err := queries.GetJournal(ctx, uid)
	require.Error(t, err, "reading a NaN amount must return an error")
	require.Contains(t, err.Error(), "NaN")

	// The same row through the sampling path service.VerifyLedger uses.
	_, err = queries.ListRecentJournals(ctx, 10)
	require.Error(t, err, "listing a NaN amount must return an error")
	require.Contains(t, err.Error(), "NaN")
}

// TestBookingIdempotency_UnparseableStoredMetadataConflicts pins I-N23: a
// stored metadata blob that does not parse used to degrade to nil, which is
// the same value a row with NO metadata produces -- so a replay carrying
// DIFFERENT metadata compared EQUAL to the stored row and resolved to
// "already done, here is the original result" instead of ErrConflict. The
// idempotency comparison must fail closed instead.
func TestBookingIdempotency_UnparseableStoredMetadataConflicts(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	fx := seedNaNFixture(t, ctx, pool)

	booker := postgres.NewBookingStore(pool)
	key := postgrestest.UniqueKey("meta-unparseable")
	input := core.CreateBookingInput{
		ClassificationCode: fx.classificationCode,
		AccountHolder:      7801,
		CurrencyUID:        fx.currencyUID,
		Amount:             decimal.NewFromInt(10),
		IdempotencyKey:     key,
		Metadata:           map[string]string{"note": "original"},
	}
	created, err := booker.CreateBooking(ctx, input)
	require.NoError(t, err)

	// Control: a genuine replay still resolves to the original row.
	replay, err := booker.CreateBooking(ctx, input)
	require.NoError(t, err, "a genuine replay must still be idempotent")
	require.Equal(t, created.UID, replay.UID)

	// Corrupt the stored blob. jsonb cannot hold a non-JSON value, so the
	// unparseable case is a valid JSON scalar where the code expects an
	// object -- json.Unmarshal into map[string]json.RawMessage fails on it
	// exactly as it would on garbage.
	_, err = pool.Exec(ctx, "UPDATE bookings SET metadata = '\"not-an-object\"'::jsonb WHERE uid = $1", created.UID)
	require.NoError(t, err)

	// The replay that used to slip through: SAME idempotency key, and NO
	// metadata. Pre-fix, the unreadable stored blob parsed to nil -- exactly
	// what a booking with no metadata produces -- so maps.Equal(nil, nil)
	// said "identical payload" and CreateBooking returned the ORIGINAL
	// booking as a successful idempotent replay. The caller was told its
	// (different) request had already been carried out.
	//
	// A payload with DIFFERENT metadata would not isolate the bug: nil vs
	// {"note":"changed"} compares unequal, so that case conflicted even
	// before the fix.
	noMetadata := input
	noMetadata.Metadata = nil
	_, err = booker.CreateBooking(ctx, noMetadata)
	require.ErrorIs(t, err, core.ErrConflict,
		"an unreadable stored metadata blob must fail closed as a conflict, never be treated as 'this row had no metadata' "+
			"and let a different payload resolve to the original result")
}

type nanFixture struct {
	journalTypeID      int64
	currencyID         int64
	classificationID   int64
	currencyUID        string
	classificationCode string
}

// seedNaNFixture creates the one currency / classification / journal type
// these pins need. Self-contained rather than reusing setupAuthFixture:
// nothing here depends on P5's signing shape.
func seedNaNFixture(t *testing.T, ctx context.Context, pool *pgxpool.Pool) nanFixture {
	t.Helper()
	suffix := time.Now().UnixNano()

	classStore := postgres.NewClassificationStore(pool)
	currencyStore := postgres.NewCurrencyStore(pool)

	cur, err := currencyStore.CreateCurrency(ctx, core.CurrencyInput{
		Code: fmt.Sprintf("NANC_%d", suffix), Name: "NaN Pin Currency", Exponent: 18,
	})
	require.NoError(t, err)
	classCode := fmt.Sprintf("nan_main_%d", suffix)
	cls, err := classStore.CreateClassification(ctx, core.ClassificationInput{
		Code: classCode, Name: "NaN Pin Main", NormalSide: core.NormalSideDebit,
		BalanceRole: core.BalanceRoleAvailable,
		Lifecycle: &core.Lifecycle{
			Initial:     "pending",
			Terminal:    []core.Status{"confirmed"},
			Transitions: map[core.Status][]core.Status{"pending": {"confirmed"}},
		},
	})
	require.NoError(t, err)
	jt, err := classStore.CreateJournalType(ctx, core.JournalTypeInput{
		Code: fmt.Sprintf("nan_jt_%d", suffix), Name: "NaN Pin Journal Type",
	})
	require.NoError(t, err)

	f := nanFixture{currencyUID: cur.UID, classificationCode: classCode}
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM currencies WHERE uid=$1", cur.UID).Scan(&f.currencyID))
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM classifications WHERE uid=$1", cls.UID).Scan(&f.classificationID))
	require.NoError(t, pool.QueryRow(ctx, "SELECT id FROM journal_types WHERE uid=$1", jt.UID).Scan(&f.journalTypeID))
	return f
}

// TestJournalsGuard_MetadataIsNotUpdatable pins the claim core/auth.go's
// CanonicalJournalDigest doc comment now makes (2026-09-02 audit, C-m5).
// That comment used to warn that "a party who can write to the journals
// table directly could in principle alter metadata on an existing row
// without invalidating auth_signature", which overstated the exposure and
// invited a maintainer to re-litigate a decision the schema had already
// covered: ledger_journals_block_arbitrary_update's mutable whitelist is
// exactly ['event_id'].
//
// Since the comment now asserts that only ledger_owner/superuser can do it,
// the application-credential half of that assertion needs a pin, or the
// comment is just prose again.
func TestJournalsGuard_MetadataIsNotUpdatable(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()
	fx := seedNaNFixture(t, ctx, pool)

	var journalID int64
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, uid)
		VALUES ($1, $2, 1::numeric, 1::numeric, '{"note":"original"}'::jsonb, 0, 'metadata-guard-pin', now(), gen_random_uuid())
		RETURNING id
	`, fx.journalTypeID, postgrestest.UniqueKey("metadata-guard")).Scan(&journalID))

	_, err := pool.Exec(ctx, `UPDATE journals SET metadata = '{"note":"tampered"}'::jsonb WHERE id = $1`, journalID)
	require.Error(t, err,
		"journals.metadata must not be updatable: the guard's mutable whitelist is ['event_id'] only")
	require.Contains(t, err.Error(), "UPDATE on journals is not allowed",
		"the refusal must come from ledger_journals_block_arbitrary_update: %v", err)
}
