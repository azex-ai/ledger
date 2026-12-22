package postgres_test

// Month partition bounds are UTC whatever the session time zone (I-13,
// migration 037). A bound is a timestamptz written as a date: PostgreSQL reads
// it in the time zone of the session that runs the DDL.

import (
	"context"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
)

const (
	shanghai = "Asia/Shanghai"
	newYork  = "America/New_York"

	hourFormat = "2006-01-02 15h"
)

func inTimeZone(t *testing.T, pool *pgxpool.Pool, tz string, fn func(context.Context, pgx.Tx) error) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT set_config('TimeZone', $1, true)", tz); err != nil {
			return err
		}
		return fn(ctx, tx)
	}))
}

// partitionBounds maps each monthly partition to "from to", in UTC.
func partitionBounds(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	out := map[string]string{}
	inTimeZone(t, pool, "UTC", func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT c.relname, regexp_replace(pg_get_expr(c.relpartbound, c.oid), '^FOR VALUES FROM \(''(.*)''\) TO \(''(.*)''\)$', '\1 \2')
			FROM pg_inherits h JOIN pg_class c ON c.oid = h.inhrelid
			WHERE h.inhparent = 'journal_entries'::regclass AND c.relname <> 'journal_entries_default'`)
		if err != nil {
			return err
		}
		var name, bounds string
		_, err = pgx.ForEachRow(rows, []any{&name, &bounds}, func() error {
			out[name] = strings.ReplaceAll(bounds, ":00:00+00", "h")
			return nil
		})
		return err
	})
	return out
}

func partitionOf(month time.Time) string { return "journal_entries_" + month.Format("y2006m01") }

// utcBounds is what partitionBounds must report for the months from first on.
func utcBounds(first time.Time, months int) map[string]string {
	out := map[string]string{}
	for i := range months {
		m := first.AddDate(0, i, 0)
		out[partitionOf(m)] = m.Format(hourFormat) + " " + m.AddDate(0, 1, 0).Format(hourFormat)
	}
	return out
}

func currentUTCMonth() time.Time {
	now := time.Now().UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// insertEntriesAt writes one balanced journal with created_at at each time.
func insertEntriesAt(t *testing.T, pool *pgxpool.Pool, at ...time.Time) {
	t.Helper()
	ctx := context.Background()
	currency := postgrestest.InternalID(t, pool, "currencies", postgrestest.SeedCurrency(t, pool, postgrestest.UniqueKey("C"), "C"))
	class := postgrestest.InternalID(t, pool, "classifications", postgrestest.SeedClassification(t, pool, postgrestest.UniqueKey("c"), "C", "debit", false))
	journalType := postgrestest.InternalID(t, pool, "journal_types", postgrestest.SeedJournalType(t, pool, postgrestest.UniqueKey("j"), "J"))
	for _, ts := range at {
		require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var journal int64
			if err := tx.QueryRow(ctx, `
				INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, effective_at, created_at, uid)
				VALUES ($1, $2, 1, 1, '{}', 0, 'partition-utc', $3, $3, gen_random_uuid()) RETURNING id`,
				journalType, postgrestest.UniqueKey("partition-utc"), ts).Scan(&journal); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `
				INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, created_at, effective_at)
				SELECT $1, 1, $2, $3, side, 1, $4, $4 FROM unnest(ARRAY['debit', 'credit']) side`,
				journal, currency, class, ts)
			return err
		}))
	}
}

func dropMonths(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for name := range partitionBounds(t, pool) {
		_, err := pool.Exec(context.Background(), "DROP TABLE "+name)
		require.NoError(t, err)
	}
}

// The baseline creates the first months itself, not through the pinned
// functions, so the migration connection has to be UTC on its own.
func TestMigrate_BaselineMonthsAreUTC(t *testing.T) {
	ctx := context.Background()
	for _, tz := range []string{shanghai, newYork} {
		for _, from := range []string{"database default", "connection string"} {
			t.Run(tz+" from the "+from, func(t *testing.T) {
				url := postgrestest.SetupRawDB(t)
				migrateURL := url
				if from == "connection string" {
					sep := "?"
					if strings.Contains(url, "?") {
						sep = "&"
					}
					migrateURL += sep + "TimeZone=" + tz
				} else {
					conn, err := pgx.Connect(ctx, url)
					require.NoError(t, err)
					_, err = conn.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{conn.Config().Database}.Sanitize()+" SET TimeZone = '"+tz+"'")
					require.NoError(t, err)
					require.NoError(t, conn.Close(ctx))
				}
				first := currentUTCMonth()
				require.NoError(t, postgres.ApplyBaselineForTest(migrateURL))
				if !first.Equal(currentUTCMonth()) {
					t.Skip("the month turned during the install")
				}

				pool, err := pgxpool.New(ctx, url)
				require.NoError(t, err)
				defer pool.Close()
				assert.Equal(t, utcBounds(first, 5), partitionBounds(t, pool))
			})
		}
	}
}

// The worker extends the horizon on the host's pool, in any time zone.
func TestPartitionFunctions_PinUTC(t *testing.T) {
	ctx := context.Background()
	for _, tz := range []string{shanghai, newYork} {
		t.Run(tz, func(t *testing.T) {
			pool := postgrestest.SetupFreshDB(t) // adds partitions
			cfg := pool.Config()
			cfg.ConnConfig.RuntimeParams["timezone"] = tz
			host, err := pgxpool.NewWithConfig(ctx, cfg)
			require.NoError(t, err)
			defer host.Close()
			store := postgres.NewPartitionStore(host)
			first := currentUTCMonth()
			require.Contains(t, partitionBounds(t, pool), partitionOf(first))

			// Month 5 and 6 by the create function, 7 and 8 by the rebalance.
			_, err = store.EnsureMonthlyPartitions(ctx, first, 6)
			require.NoError(t, err)
			insertEntriesAt(t, pool, first.AddDate(0, 8, 0).Add(-time.Microsecond), first.AddDate(0, 8, 0))
			_, err = store.RebalanceDefault(ctx, first, 6)
			require.NoError(t, err)

			assert.Equal(t, utcBounds(first, 9), partitionBounds(t, pool))
			hasRows, err := store.DefaultPartitionHasRows(ctx)
			require.NoError(t, err)
			assert.False(t, hasRows)
		})
	}
}

// Migration 037 on databases whose months were built in other time zones.
// The months are in 2031 so that the expectations are literal; New York
// changes to summer time on 9 March.
func TestMigration037_MovesExistingBoundsToUTC(t *testing.T) {
	const file = "sql/migrations/037_partition_bounds_utc"
	up, err := os.ReadFile(file + ".up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile(file + ".down.sql")
	require.NoError(t, err)

	month := func(m int) time.Time { return time.Date(2031, time.Month(m), 1, 0, 0, 0, 0, time.UTC) }
	utc := utcBounds(month(1), 4)
	except := func(changed map[string]string) map[string]string {
		out := maps.Clone(utc)
		maps.Copy(out, changed)
		return out
	}

	for _, tc := range []struct {
		name    string
		tz      [4]string // time zone each month was built in
		entries []time.Time
		before  string // bounds of 2031-02
		want    map[string]string
	}{
		{name: "UTC", tz: [4]string{"UTC", "UTC", "UTC", "UTC"},
			entries: []time.Time{month(1), month(2).Add(-time.Microsecond), month(2)},
			before:  "2031-02-01 00h 2031-03-01 00h", want: utc},
		{name: "Shanghai", tz: [4]string{shanghai, shanghai, shanghai, shanghai},
			entries: []time.Time{month(1), month(2).Add(-8*time.Hour - time.Microsecond), month(2)},
			before:  "2031-01-31 16h 2031-02-28 16h", want: utc},
		{name: "New York", tz: [4]string{newYork, newYork, newYork, newYork},
			entries: []time.Time{month(2).Add(-time.Microsecond), month(2).Add(5 * time.Hour)},
			before:  "2031-02-01 05h 2031-03-01 05h", want: utc},
		{name: "Shanghai then UTC, the gap closes", tz: [4]string{shanghai, "UTC", "UTC", "UTC"},
			entries: []time.Time{month(1), month(2)},
			before:  "2031-02-01 00h 2031-03-01 00h", want: utc},
		// An entry between the old bound and UTC midnight would have to move
		// to the other month: that bound stays, for both months.
		{name: "Shanghai, entry on the old bound", tz: [4]string{shanghai, shanghai, shanghai, shanghai},
			entries: []time.Time{month(2).Add(-8 * time.Hour)},
			before:  "2031-01-31 16h 2031-02-28 16h",
			want: except(map[string]string{
				"journal_entries_y2031m01": "2031-01-01 00h 2031-01-31 16h",
				"journal_entries_y2031m02": "2031-01-31 16h 2031-03-01 00h"})},
		{name: "New York, entry on the UTC midnight", tz: [4]string{newYork, newYork, newYork, newYork},
			entries: []time.Time{month(3)},
			before:  "2031-02-01 05h 2031-03-01 05h",
			want: except(map[string]string{
				"journal_entries_y2031m02": "2031-02-01 00h 2031-03-01 05h",
				"journal_entries_y2031m03": "2031-03-01 05h 2031-04-01 00h"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := postgrestest.SetupFreshDB(t) // rebuilds partitions
			ctx := context.Background()
			_, err := pool.Exec(ctx, string(down))
			require.NoError(t, err)
			dropMonths(t, pool)
			for i, tz := range tc.tz {
				m := month(i + 1)
				inTimeZone(t, pool, tz, func(ctx context.Context, tx pgx.Tx) error {
					_, err := tx.Exec(ctx, "SELECT ledger_create_monthly_partition($1, $2, $3)",
						partitionOf(m), m.Format(time.DateOnly), m.AddDate(0, 1, 0).Format(time.DateOnly))
					return err
				})
			}
			require.Equal(t, tc.before, partitionBounds(t, pool)["journal_entries_y2031m02"], "test setup")
			insertEntriesAt(t, pool, tc.entries...)

			read := func(query string) (all string) {
				t.Helper()
				require.NoError(t, pool.QueryRow(ctx, query).Scan(&all))
				return all
			}
			const entries = `SELECT string_agg(e::text, E'\n' ORDER BY id) FROM journal_entries e`
			const catalogue = `
				SELECT string_agg(format('%s owner=%s acl=%s indexes=%s triggers=%s constraints=%s', c.relname, c.relowner::regrole, c.relacl,
					(SELECT count(*) FROM pg_index WHERE indrelid = c.oid),
					(SELECT string_agg(format('%s:%s', tgname, tgenabled), ',' ORDER BY tgname) FROM pg_trigger WHERE tgrelid = c.oid AND NOT tgisinternal),
					(SELECT string_agg(conname, ',' ORDER BY conname) FROM pg_constraint WHERE conrelid = c.oid)), E'\n' ORDER BY c.relname)
				FROM pg_inherits h JOIN pg_class c ON c.oid = h.inhrelid WHERE h.inhparent = 'journal_entries'::regclass`
			entriesBefore, catalogueBefore := read(entries), read(catalogue)

			_, err = pool.Exec(ctx, string(up))
			require.NoError(t, err)
			assert.Equal(t, tc.want, partitionBounds(t, pool))
			assert.Equal(t, entriesBefore, read(entries), "entries must not change")
			assert.Equal(t, catalogueBefore, read(catalogue), "a re-attached month keeps its owner, grants, indexes, triggers and constraints")

			// The horizon goes on from there, and no instant is uncovered.
			store := postgres.NewPartitionStore(pool)
			_, err = store.EnsureMonthlyPartitions(ctx, month(1), 5)
			require.NoError(t, err)
			var instants []time.Time
			for m := 2; m <= 6; m++ {
				for _, d := range []time.Duration{-8 * time.Hour, -time.Microsecond, 0, 4 * time.Hour, 5 * time.Hour} {
					instants = append(instants, month(m).Add(d))
				}
			}
			insertEntriesAt(t, pool, instants...)
			hasRows, err := store.DefaultPartitionHasRows(ctx)
			require.NoError(t, err)
			assert.False(t, hasRows, "every instant around a month's start has a monthly partition")
		})
	}
}

// What 037 cannot repair: an entry at the last bound, which means the horizon
// had already lapsed. The migration leaves that bound, and the repair in
// RUNBOOK §11 works.
func TestMigration037_LapsedHorizonIsLeftToTheRunbook(t *testing.T) {
	up, err := os.ReadFile("sql/migrations/037_partition_bounds_utc.up.sql")
	require.NoError(t, err)
	pool := postgrestest.SetupFreshDB(t) // rebuilds partitions
	ctx := context.Background()
	dropMonths(t, pool)
	inTimeZone(t, pool, newYork, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "CREATE TABLE journal_entries_y2031m01 PARTITION OF journal_entries FOR VALUES FROM ('2031-01-01') TO ('2031-02-01')")
		return err
	})
	february := time.Date(2031, 2, 1, 0, 0, 0, 0, time.UTC)
	insertEntriesAt(t, pool, february)

	_, err = pool.Exec(ctx, string(up))
	require.NoError(t, err)
	require.Equal(t, map[string]string{"journal_entries_y2031m01": "2031-01-01 00h 2031-02-01 05h"}, partitionBounds(t, pool))
	store := postgres.NewPartitionStore(pool)
	_, err = store.EnsureMonthlyPartitions(ctx, february, 1)
	require.Error(t, err, "sanity: this is the state the runbook repairs")

	_, err = pool.Exec(ctx, `
		CREATE TABLE journal_entries_y2031m02 PARTITION OF journal_entries
		    FOR VALUES FROM ('2031-02-01 05:00:00+00') TO ('2031-03-01 00:00:00+00');
		ALTER TABLE journal_entries_y2031m02 OWNER TO ledger_owner`)
	require.NoError(t, err)
	_, err = store.EnsureMonthlyPartitions(ctx, february, 1)
	require.NoError(t, err)
	assert.Equal(t, "2031-03-01 00h 2031-04-01 00h", partitionBounds(t, pool)["journal_entries_y2031m03"])
}
