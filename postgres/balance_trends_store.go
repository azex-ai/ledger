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
// Gap-filling is done at the SQL level via generate_series; today's balance
// is overridden with the live checkpoint+delta value computed in Go.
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
	rows, err := s.q.GetBalanceTrendGapFill(ctx, sqlcgen.GetBalanceTrendGapFillParams{
		FromDate:         pgtype.Date{Time: from, Valid: true},
		UntilDate:        pgtype.Date{Time: until, Valid: true},
		Holder:           filter.AccountHolder,
		CurrencyID:       cur.ID,
		ClassificationID: classificationID,
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: balance trends: gap fill query: %w", err)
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

	points := make([]core.BalanceTrendPoint, 0, len(rows))
	for _, row := range rows {
		if !row.Day.Valid {
			continue
		}
		day := time.Date(row.Day.Time.Year(), row.Day.Time.Month(), row.Day.Time.Day(), 0, 0, 0, 0, time.UTC)

		bal, err := numericToDecimal(row.Balance)
		if err != nil {
			return nil, fmt.Errorf("postgres: balance trends: convert balance on %s: %w", day.Format("2006-01-02"), err)
		}
		inflow, err := numericToDecimal(row.Inflow)
		if err != nil {
			return nil, fmt.Errorf("postgres: balance trends: convert inflow on %s: %w", day.Format("2006-01-02"), err)
		}
		outflow, err := numericToDecimal(row.Outflow)
		if err != nil {
			return nil, fmt.Errorf("postgres: balance trends: convert outflow on %s: %w", day.Format("2006-01-02"), err)
		}

		if includeToday && day.Equal(today) {
			bal = liveBalance
		}

		points = append(points, core.BalanceTrendPoint{
			Date:    day,
			Balance: bal,
			Inflow:  inflow,
			Outflow: outflow,
		})
	}

	return points, nil
}
