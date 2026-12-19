package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

// SnapshotExtraStore implements SparseSnapshotter, SnapshotCountReader, and
// LiveBalanceMerger on top of the same pool used by RollupAdapter.
type SnapshotExtraStore struct {
	pool *pgxpool.Pool
	q    *sqlcgen.Queries
	dims *dimCache
}

// NewSnapshotExtraStore creates a SnapshotExtraStore.
func NewSnapshotExtraStore(pool *pgxpool.Pool) *SnapshotExtraStore {
	return &SnapshotExtraStore{pool: pool, q: sqlcgen.New(pool), dims: dimCacheFor(pool)}
}

// WithDB returns a transaction-bound clone. The dimension cache is safe to
// share because it only caches immutable identifiers.
func (s *SnapshotExtraStore) WithDB(db DBTX) *SnapshotExtraStore {
	return &SnapshotExtraStore{q: sqlcgen.New(db), dims: dimCacheForTx(s.dims)}
}

// Compile-time interface assertions.
var (
	_ core.SparseSnapshotter   = (*SnapshotExtraStore)(nil)
	_ core.SnapshotCountReader = (*SnapshotExtraStore)(nil)
	_ core.LiveBalanceMerger   = (*SnapshotExtraStore)(nil)
)

// --- SparseSnapshotter ---

// UpsertSnapshotSparse inserts snap only when the balance differs from the
// most recent existing snapshot before snap.SnapshotDate. Returns true when
// a row was actually written.
func (s *SnapshotExtraStore) UpsertSnapshotSparse(ctx context.Context, snap core.BalanceSnapshot) (bool, error) {
	cur, err := s.dims.currencyByUIDOrErr(ctx, s.q, snap.CurrencyUID)
	if err != nil {
		return false, err
	}
	cls, err := s.dims.classByUIDOrErr(ctx, s.q, snap.ClassificationUID)
	if err != nil {
		return false, err
	}

	// Check whether a prior snapshot exists for this account dimension.
	prev, err := s.q.GetLatestSnapshotBefore(ctx, sqlcgen.GetLatestSnapshotBeforeParams{
		AccountHolder:    snap.AccountHolder,
		CurrencyID:       cur.ID,
		ClassificationID: cls.ID,
		SnapshotDate:     pgtype.Date{Time: snap.SnapshotDate.UTC(), Valid: true},
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("postgres: snapshot_extra: get latest before: %w", err)
	}

	// If the balance is unchanged from the previous snapshot, skip the write.
	if err == nil {
		prevBalance := mustNumericToDecimal(prev.Balance)
		if snap.Balance.Equal(prevBalance) {
			return false, nil
		}
	}

	// Write the snapshot.
	if err := s.q.InsertSnapshot(ctx, sqlcgen.InsertSnapshotParams{
		AccountHolder:    snap.AccountHolder,
		CurrencyID:       cur.ID,
		ClassificationID: cls.ID,
		SnapshotDate:     pgtype.Date{Time: snap.SnapshotDate.UTC(), Valid: true},
		Balance:          decimalToNumeric(snap.Balance),
	}); err != nil {
		return false, fmt.Errorf("postgres: snapshot_extra: insert snapshot: %w", err)
	}
	return true, nil
}

// --- SnapshotCountReader ---

// CountSnapshots returns the total number of rows in balance_snapshots.
func (s *SnapshotExtraStore) CountSnapshots(ctx context.Context) (int64, error) {
	n, err := s.q.CountSnapshotsTotal(ctx)
	if err != nil {
		return 0, fmt.Errorf("postgres: snapshot_extra: count snapshots: %w", err)
	}
	return n, nil
}

// EarliestJournalDate returns the effective_at of the oldest journal_entry
// row (business date, not write date), or time.Time{} when the table is empty.
func (s *SnapshotExtraStore) EarliestJournalDate(ctx context.Context) (time.Time, error) {
	raw, err := s.q.GetEarliestJournalDate(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("postgres: snapshot_extra: earliest journal: %w", err)
	}
	t, err := anyToTime(raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("postgres: snapshot_extra: earliest journal: convert: %w", err)
	}
	// epoch sentinel means no rows exist.
	if t.IsZero() || t.Year() <= 1970 {
		return time.Time{}, nil
	}
	return t, nil
}

// --- LiveBalanceMerger ---

// MergeWithLive combines the sparse historical rows and today's checkpoint
// plus entries posted since the checkpoint, on one database snapshot.
func (s *SnapshotExtraStore) MergeWithLive(ctx context.Context, holder int64, currencyUID string, startDate, endDate time.Time) ([]core.BalanceSnapshot, error) {
	start := startDate.UTC().Truncate(24 * time.Hour)
	end := endDate.UTC().Truncate(24 * time.Hour)
	if end.Before(start) {
		return nil, fmt.Errorf("postgres: snapshot range: end before start: %w", core.ErrInvalidInput)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	includeToday := !start.After(today) && !end.Before(today)
	if includeToday && s.pool != nil {
		tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, fmt.Errorf("postgres: snapshot_extra: begin: %w", err)
		}
		defer tx.Rollback(ctx)
		s = s.WithDB(tx)
	}
	cur, err := s.dims.currencyByUIDOrErr(ctx, s.q, currencyUID)
	if err != nil {
		return nil, err
	}
	if start.After(today) {
		return []core.BalanceSnapshot{}, nil
	}
	if includeToday {
		end = today.AddDate(0, 0, -1)
	}
	var result []core.BalanceSnapshot
	if !end.Before(start) {
		result, err = storedSnapshots(ctx, s.q, s.dims, holder, cur.ID, currencyUID, start, end)
		if err != nil {
			return nil, err
		}
	}
	if !includeToday {
		return result, nil
	}

	live, err := liveReportBalances(ctx, s.q, holder, cur.ID)
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(live)) {
		cls, err := s.dims.classByIDOrErr(ctx, s.q, id)
		if err != nil {
			return nil, err
		}
		result = append(result, core.BalanceSnapshot{
			AccountHolder: holder, CurrencyUID: currencyUID, ClassificationUID: cls.UID,
			SnapshotDate: today, Balance: live[id],
		})
	}

	// Preserve the zero position for purely historical classifications.
	if len(live) == 0 {
		seen := make(map[string]bool)
		for _, row := range result {
			if !seen[row.ClassificationUID] {
				seen[row.ClassificationUID] = true
				row.SnapshotDate, row.Balance = today, decimal.Zero
				result = append(result, row)
			}
		}
	}
	return result, nil
}

// liveReportBalances includes archived positions for presentation. Keep
// reservation verification tied to the entry-derived dimension set.
func liveReportBalances(ctx context.Context, q *sqlcgen.Queries, holder, currencyID int64) (map[int64]decimal.Decimal, error) {
	// The ordinary balance query discovers dimensions from entries only.
	// Preserve checkpoint-only positions for archived history in this report.
	rows, err := q.ListComputedBalancesForHolders(ctx, sqlcgen.ListComputedBalancesForHoldersParams{
		CurrencyID: currencyID, HolderIds: []int64{holder},
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: live report: live balances: %w", err)
	}
	checkpoints, err := q.GetBalanceCheckpoints(ctx, sqlcgen.GetBalanceCheckpointsParams{
		AccountHolder: holder, CurrencyID: currencyID,
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: live report: checkpoints: %w", err)
	}
	live := make(map[int64]pgtype.Numeric, len(rows))
	for _, cp := range checkpoints {
		live[cp.ClassificationID] = cp.Balance
	}
	for _, row := range rows {
		live[row.ClassificationID] = row.Balance
	}
	balances := make(map[int64]decimal.Decimal, len(live))
	for id, raw := range live {
		balance, err := numericToDecimal(raw)
		if err != nil {
			return nil, fmt.Errorf("postgres: live report: classification %d: %w", id, err)
		}
		balances[id] = balance
	}
	return balances, nil
}
