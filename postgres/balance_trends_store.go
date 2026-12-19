package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

// BalanceTrendsStore implements core.BalanceTrendReader using PostgreSQL.
// Sparse daily changes are accumulated in order. Today's balance uses the
// live checkpoint and delta on the same database snapshot.
type BalanceTrendsStore struct {
	pool        *pgxpool.Pool
	q           *sqlcgen.Queries
	ledgerStore *LedgerStore // used for live balance override
	dims        *dimCache
}

// Compile-time check.
var _ core.BalanceTrendReader = (*BalanceTrendsStore)(nil)

// NewBalanceTrendsStore creates a BalanceTrendsStore backed by a connection pool.
func NewBalanceTrendsStore(pool *pgxpool.Pool, ledgerStore *LedgerStore) *BalanceTrendsStore {
	return &BalanceTrendsStore{
		pool:        pool,
		q:           sqlcgen.New(pool),
		ledgerStore: ledgerStore,
		dims:        dimCacheFor(pool),
	}
}

// WithDB returns a clone bound to an existing transaction.
func (s *BalanceTrendsStore) WithDB(db DBTX, ls *LedgerStore) *BalanceTrendsStore {
	return &BalanceTrendsStore{
		q:           sqlcgen.New(db),
		ledgerStore: ls,
		dims:        dimCacheForTx(s.dims),
	}
}

// GetBalanceTrends returns one BalanceTrendPoint per calendar day in
// [filter.From, filter.Until].
//
// Missing snapshots are supplied by the day's signed flows. When the
// window includes today, read the live balance and flows on one snapshot.
func (s *BalanceTrendsStore) GetBalanceTrends(ctx context.Context, filter core.BalanceTrendFilter) ([]core.BalanceTrendPoint, error) {
	from := filter.From.UTC().Truncate(24 * time.Hour)
	until := filter.Until.UTC().Truncate(24 * time.Hour)
	if until.Before(from) {
		return nil, fmt.Errorf("postgres: balance trends: until must not be before from: %w", core.ErrInvalidInput)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	includeToday := !today.Before(from) && !today.After(until)
	if includeToday && s.pool != nil {
		tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, fmt.Errorf("postgres: balance trends: begin: %w", err)
		}
		defer tx.Rollback(ctx)
		s = s.WithDB(tx, s.ledgerStore.WithDB(tx))
	}

	cur, err := s.dims.currencyByUIDOrErr(ctx, s.q, filter.CurrencyUID)
	if err != nil {
		return nil, err
	}
	classificationID := int64(0)
	if filter.ClassificationUID != "" {
		d, err := s.dims.classByUIDOrErr(ctx, s.q, filter.ClassificationUID)
		if err != nil {
			return nil, err
		}
		classificationID = d.ID
	}
	rows, err := balanceHistory(ctx, s.q, filter.AccountHolder, cur.ID, classificationID, from, until)
	if err != nil {
		return nil, fmt.Errorf("postgres: balance trends: history: %w", err)
	}

	var liveBalance decimal.Decimal
	if includeToday {
		if filter.ClassificationUID == "" {
			balances, err := s.ledgerStore.GetBalances(ctx, filter.AccountHolder, filter.CurrencyUID)
			if err != nil {
				return nil, fmt.Errorf("postgres: balance trends: live balances: %w", err)
			}
			for _, b := range balances {
				liveBalance = liveBalance.Add(b.Balance)
			}
		} else {
			liveBalance, err = s.ledgerStore.GetBalance(ctx, filter.AccountHolder, filter.CurrencyUID, filter.ClassificationUID)
			if err != nil {
				return nil, fmt.Errorf("postgres: balance trends: live balance: %w", err)
			}
		}
	}

	var balance decimal.Decimal
	points := make([]core.BalanceTrendPoint, 0, len(rows))
	for day := from; !day.After(until); day = day.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		point := core.BalanceTrendPoint{Date: day}
		for len(rows) > 0 && rows[0].Day.Time.Equal(day) {
			row := rows[0]
			rows = rows[1:]
			delta, err := numericToDecimal(row.Delta)
			if err != nil {
				return nil, fmt.Errorf("postgres: balance trends: delta: %w", err)
			}
			in, err := numericToDecimal(row.Inflow)
			if err != nil {
				return nil, fmt.Errorf("postgres: balance trends: inflow: %w", err)
			}
			out, err := numericToDecimal(row.Outflow)
			if err != nil {
				return nil, fmt.Errorf("postgres: balance trends: outflow: %w", err)
			}
			balance = balance.Add(delta)
			point.Inflow = point.Inflow.Add(in)
			point.Outflow = point.Outflow.Add(out)
		}
		point.Balance = balance
		if day.Equal(today) {
			point.Balance = liveBalance
		}
		points = append(points, point)
	}
	return points, nil
}

// balanceHistory supplies sparse snapshots, as-of positions and daily totals
// from the same statement. The first day includes the opening position.
func balanceHistory(ctx context.Context, q *sqlcgen.Queries, holder, currency, class int64, from, until time.Time) ([]sqlcgen.ListBalanceHistoryRow, error) {
	return q.ListBalanceHistory(ctx, sqlcgen.ListBalanceHistoryParams{
		Holder: holder, CurrencyID: currency, ClassificationID: class,
		FromDate:  pgtype.Date{Time: from.UTC(), Valid: true},
		UntilDate: pgtype.Date{Time: until.UTC(), Valid: true},
	})
}
