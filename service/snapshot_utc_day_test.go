package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/service"
)

// poolInTimeZone opens a second pool on pool's database whose sessions run in
// zone. It is a startup parameter, so it wins over the server's own setting
// and over PGTZ, and every connection of the pool has it.
func poolInTimeZone(t *testing.T, pool *pgxpool.Pool, zone string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["timezone"] = zone
	zoned, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(zoned.Close)

	var got string
	require.NoError(t, zoned.QueryRow(ctx, "SELECT current_setting('TimeZone')").Scan(&got))
	require.Equal(t, zone, got)
	return zoned
}

// TestSnapshotDrift_DayIsUTCInEverySessionTimeZone pins the day boundary of
// the snapshot_integrity check (M4/I-23) to UTC, the one the snapshot writer
// uses. The recompute once compared effective_at with a bare date, which
// PostgreSQL reads as midnight in the session's time zone: east of UTC it
// dropped the last hours of the day, west of UTC it took in the first hours
// of the next one. Both report a correct snapshot as drift, and both accept a
// snapshot that is wrong by exactly those entries.
//
// All dates are fixed, so the result does not depend on when the test runs.
func TestSnapshotDrift_DayIsUTCInEverySessionTimeZone(t *testing.T) {
	day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
	const tick = time.Microsecond // PostgreSQL's timestamp resolution

	for _, zone := range []string{"UTC", "Asia/Shanghai", "America/New_York", "Pacific/Kiritimati"} {
		t.Run(zone, func(t *testing.T) {
			ctx := context.Background()
			pool := poolInTimeZone(t, postgrestest.SetupDB(t), zone)

			currencyUID := postgrestest.SeedCurrency(t, pool, "USDT", "Tether")
			classUID := postgrestest.SeedClassification(t, pool, "wallet_utc", "Wallet", "debit", false)
			sysClassUID := postgrestest.SeedClassification(t, pool, "custodial_utc", "Custodial", "credit", true)
			jtUID := postgrestest.SeedJournalType(t, pool, "utc_deposit", "Deposit")

			// One entry on each side of both ends of the UTC day. Distinct
			// powers of ten: the balance names the entries it counted.
			const holder = int64(9700)
			for _, e := range []struct {
				at     time.Time
				amount int64
			}{
				{day.Add(-tick), 1},
				{day, 10},
				{day.Add(24*time.Hour - tick), 100},
				{day.Add(24 * time.Hour), 1000},
			} {
				seedJournal(t, pool, jtUID, holder, currencyUID, classUID, sysClassUID,
					decimal.NewFromInt(e.amount), e.at, postgrestest.UniqueKey("utc-day"))
			}

			rollup := postgres.NewRollupAdapter(pool)
			engine := core.NewEngine()
			require.NoError(t, service.NewSnapshotService(rollup, rollup, engine).CreateDailySnapshot(ctx, day))

			classID := postgrestest.InternalID(t, pool, "classifications", classUID)
			var stored decimal.Decimal
			require.NoError(t, pool.QueryRow(ctx,
				"SELECT balance::text FROM balance_snapshots WHERE account_holder = $1 AND classification_id = $2 AND snapshot_date = '2026-03-10'",
				holder, classID).Scan(&stored))
			require.Equal(t, "111", stored.String(), "the snapshot covers the UTC day")

			adapter := postgres.NewReconcileAdapter(pool)
			full := service.NewFullReconciliationService(
				service.NewReconciliationService(rollup, rollup, rollup, rollup, engine),
				adapter, service.FullReconciliationConfig{}, engine)
			snapshotCheckPasses := func() bool {
				report, err := full.RunFullReconciliation(ctx)
				require.NoError(t, err)
				return findCheck(t, report, "snapshot_integrity").Passed
			}
			drifts, err := adapter.LatestSnapshotDrift(ctx, 10)
			require.NoError(t, err)
			assert.Empty(t, drifts, "a correct snapshot must not be reported as drift")
			assert.True(t, snapshotCheckPasses(), "the full suite must accept a correct snapshot")

			// Snapshots wrong by exactly the entries a session-local day
			// would misplace: 11 lacks the day's last entry (what a zone east
			// of UTC recomputed), 1111 has the next day's first (west).
			for _, wrong := range []int64{11, 1111} {
				_, err = pool.Exec(ctx,
					"UPDATE balance_snapshots SET balance = $1::bigint WHERE account_holder = $2 AND classification_id = $3",
					wrong, holder, classID)
				require.NoError(t, err)

				drifts, err = adapter.LatestSnapshotDrift(ctx, 10)
				require.NoError(t, err)
				if assert.Len(t, drifts, 1, "a snapshot of %d must be reported", wrong) {
					assert.Equal(t, holder, drifts[0].AccountHolder)
					assert.Equal(t, "111", drifts[0].RecomputedBalance.String())
				}
				assert.False(t, snapshotCheckPasses(), "the full suite must report a snapshot of %d", wrong)
			}
		})
	}
}
