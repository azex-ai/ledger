package postgres_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/postgrestest"
)

// TestListHolderTransactions_MaterializedMatchesInlined compares the shipped
// statement, row by row, with the same statement without MATERIALIZED on
// page_user_holders. The keyword is there for cost only
// (TestListHolderTransactions_PageCostDoesNotGrowWithTheTable); it must not
// change a single row, on any page, for any holder.
//
// Each walk is also checked against the journal ids read straight from the
// entries, so two forms that are wrong in the same way do not pass.
func TestListHolderTransactions_MaterializedMatchesInlined(t *testing.T) {
	t.Parallel()
	pool := postgrestest.SetupDB(t)
	ctx := context.Background()

	shipped, params := generatedQuery(t, "sqlcgen/holder.sql.go", "listHolderTransactionRows")
	inlined := strings.Replace(shipped, "page_user_holders AS MATERIALIZED (", "page_user_holders AS (", 1)
	require.NotEqual(t, shipped, inlined, "page_user_holders is no longer MATERIALIZED; there is nothing to compare")

	const user, other, stranger = int64(8101), int64(8102), int64(8199)
	seedMixedJournals(t, pool, user, other)

	page := func(sql string, holder, cursor, limit int64) [][]any {
		args := make([]any, len(params))
		for i, name := range params {
			switch name {
			case "AccountHolder":
				args[i] = holder
			case "CursorID":
				args[i] = cursor
			case "PageLimit":
				args[i] = limit
			default:
				t.Fatalf("ListHolderTransactionRows gained parameter %q; teach this test how to bind it", name)
			}
		}
		rows, err := pool.Query(ctx, sql, args...)
		require.NoError(t, err)
		got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([]any, error) { return r.Values() })
		require.NoError(t, err)
		return got
	}

	// user and other each hold several accounts (currency x classification);
	// -user is the system side of the same journals; stranger has none.
	for _, holder := range []int64{user, other, -user, stranger} {
		rows, err := pool.Query(ctx, `
			SELECT DISTINCT je.journal_id FROM journal_entries je
			JOIN classifications c ON c.id = je.classification_id
			WHERE je.account_holder = $1 AND c.balance_role IN ('available', 'pending', 'locked')
			ORDER BY je.journal_id DESC`, holder)
		require.NoError(t, err)
		want, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		require.NoError(t, err)
		require.Equal(t, holder == stranger, len(want) == 0)
		if holder == user {
			require.Greater(t, len(want), 100, "the fixture must fill more than one page of 100")
			require.NotZero(t, len(want)%100)
		}

		whole := page(shipped, holder, 0, 1_000_000)

		// Pages of 1 end on a page that is exactly full, pages of 100 on one
		// that is not.
		for _, limit := range []int64{1, 3, 20, 100} {
			t.Run(fmt.Sprintf("holder=%d/limit=%d", holder, limit), func(t *testing.T) {
				walked, ids := [][]any{}, []int64{}
				for cursor := int64(0); ; {
					got := page(shipped, holder, cursor, limit)
					require.Equal(t, page(inlined, holder, cursor, limit), got, "page after cursor %d", cursor)
					if len(got) == 0 {
						break
					}
					onPage := 0
					for _, row := range got {
						id := row[0].(int64)
						if cursor == 0 || id != cursor {
							onPage++
							ids = append(ids, id)
						}
						cursor = id
					}
					require.LessOrEqual(t, int64(onPage), limit)
					walked = append(walked, got...)
				}
				require.Equal(t, want, ids, "the walk skipped, repeated or reordered a journal")
				require.Equal(t, whole, walked, "the pages do not add up to the unpaged listing")
			})
		}
	}
}

// seedMixedJournals writes 30 rounds of ten journal shapes over three
// currencies, five classifications and four monthly partitions.
func seedMixedJournals(t *testing.T, pool *pgxpool.Pool, user, other int64) {
	t.Helper()
	ctx := context.Background()

	var cur [3]int64
	for i, code := range []string{"MIX-A", "MIX-B", "MIX-C"} {
		cur[i] = postgrestest.InternalID(t, pool, "currencies", postgrestest.SeedCurrency(t, pool, code, code))
	}
	class := func(code, side, role string) int64 {
		return postgrestest.InternalID(t, pool, "classifications",
			postgrestest.SeedClassificationWithRole(t, pool, code, code, side, false, role))
	}
	available := class("mix_available", "debit", "available")
	pending := class("mix_pending", "debit", "pending")
	locked := class("mix_locked", "credit", "locked")
	memo := class("mix_memo", "debit", "memo")
	system := class("mix_system", "credit", "available")
	var types [2]int64
	types[0] = postgrestest.InternalID(t, pool, "journal_types", postgrestest.SeedJournalType(t, pool, "jt_mix_plain", "Plain"))
	types[1] = postgrestest.InternalID(t, pool, "journal_types",
		postgrestest.SeedJournalTypeWithHolderKind(t, pool, "jt_mix_fee", "Fee", "fee"))

	type entry struct {
		holder, currency, class int64
		side                    string
		amount                  int
	}
	const dr, cr = "debit", "credit"
	sys := -user
	shapes := []struct {
		metadata string
		reversal bool
		entries  []entry
	}{
		{entries: []entry{{user, cur[0], available, dr, 5}, {sys, cur[0], system, cr, 5}}},
		// Two currencies in one journal.
		{entries: []entry{{user, cur[0], available, cr, 2}, {sys, cur[0], system, dr, 2},
			{user, cur[1], available, dr, 9}, {sys, cur[1], system, cr, 9}}},
		// Across the user's own classifications.
		{entries: []entry{{user, cur[0], available, cr, 3}, {user, cur[0], pending, dr, 3}}},
		{entries: []entry{{user, cur[1], available, cr, 5}, {user, cur[1], locked, dr, 4}, {sys, cur[1], system, dr, 1}}},
		// Two users in one journal, with and without quotes.
		{metadata: `{"conversion_quotes":"shared","memo":"batch"}`,
			entries: []entry{{user, cur[0], available, cr, 2}, {other, cur[0], available, cr, 3}, {sys, cur[0], system, dr, 5}}},
		{entries: []entry{{user, cur[2], memo, dr, 1}, {other, cur[2], pending, dr, 1}, {sys, cur[2], system, cr, 2}}},
		// Only a memo entry for user: not on user's page at all.
		{entries: []entry{{user, cur[0], memo, dr, 1}, {sys, cur[0], system, cr, 1}}},
		{entries: []entry{{other, cur[1], available, dr, 7}, {sys, cur[1], system, cr, 7}}},
		{reversal: true, metadata: `{"memo":"undo"}`,
			entries: []entry{{user, cur[0], available, cr, 5}, {sys, cur[0], system, dr, 5}}},
		// Three currencies, a different classification in each.
		{metadata: `{"conversion_quotes":"own"}`,
			entries: []entry{{user, cur[0], available, dr, 1}, {sys, cur[0], system, cr, 1},
				{user, cur[1], pending, dr, 2}, {sys, cur[1], system, cr, 2},
				{user, cur[2], locked, cr, 3}, {sys, cur[2], system, dr, 3}}},
	}

	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		for round := range 30 {
			var first int64
			for s, shape := range shapes {
				at := month.AddDate(0, round%4, round%27).Add(time.Duration(s) * time.Minute)
				total := 0
				for _, e := range shape.entries {
					if e.side == dr {
						total += e.amount
					}
				}
				metadata := shape.metadata
				if metadata == "" {
					metadata = "{}"
				}
				var reversalOf *int64
				if shape.reversal {
					reversalOf = &first
				}
				var id int64
				if err := tx.QueryRow(ctx, `
					INSERT INTO journals (journal_type_id, uid, idempotency_key, total_debit, total_credit, metadata, reversal_of, effective_at, created_at)
					VALUES ($1, gen_random_uuid(), $2, $3, $3, $4, $5, $6, $6) RETURNING id`,
					types[s%2], fmt.Sprintf("mix-%d-%d", round, s), total, metadata, reversalOf, at).Scan(&id); err != nil {
					return err
				}
				if s == 0 {
					first = id
				}
				for _, e := range shape.entries {
					if _, err := tx.Exec(ctx, `
						INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, created_at, effective_at)
						VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
						id, e.holder, e.currency, e.class, e.side, e.amount, at); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}))
	require.NoError(t, analyze(pool, "journals", "journal_entries", "classifications"))
}
