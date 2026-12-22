-- 037: month partition bounds of journal_entries are UTC, whatever the
-- session time zone.
--
-- A partition bound is a timestamptz written as a date, so PostgreSQL reads
-- it in the session's time zone. The months themselves are computed in UTC
-- (postgres/partition_store.go), but the two functions below ran in the time
-- zone of whoever called them, and 001 in that of the migration connection.
-- Measured, building a month in one time zone and the next in another:
--
--   built in           next month in      result
--   UTC                Asia/Shanghai      overlap: the month cannot be created
--   UTC                America/New_York   5 h between the months uncovered
--   Asia/Shanghai      UTC                8 h between the months uncovered
--   America/New_York   UTC                overlap: the month cannot be created
--
-- Entries are never lost (the default partition takes them), but an entry in
-- an uncovered gap has no month to move to, so every later rebalance fails.
--
-- Pinned on the functions and not on the worker's connection: the pool
-- belongs to the host application. CREATE OR REPLACE drops these settings;
-- restate both when replacing either function
-- (postgres.TestPartitionFunctions_PinUTC).
ALTER FUNCTION ledger_create_monthly_partition(text, date, date) SET TimeZone = 'UTC';
ALTER FUNCTION ledger_rebalance_default_partition(date, date)    SET TimeZone = 'UTC';

-- Existing months. A database built and run in one non-UTC time zone had
-- months that met each other exactly; the pin alone would open the gap or the
-- overlap above at its next month. So move its bounds to UTC midnight.
-- On a database built in UTC the first query finds nothing and this block
-- does nothing else.
--
-- No row moves: a month is detached and attached again with its new bounds
-- (ATTACH checks every row against them). A bound stays where it is when an
-- entry lies between it and UTC midnight, because that entry would have to
-- change partition; both months that share the bound see the same entries, so
-- they stay adjacent. The last bound decides whether the next month fits. It
-- is months ahead of now() unless the horizon has lapsed; RUNBOOK §11 has the
-- query that lists bounds left behind.
--
-- Takes ACCESS EXCLUSIVE on journal_entries and scans the months it
-- re-attaches, only on a database that needs it.
DO $$
DECLARE
    v_names text[] := '{}';
    v_froms timestamptz[] := '{}';
    v_tos   timestamptz[] := '{}';
    v_from  timestamptz;
    v_to    timestamptz;
    r       record;
    i       int;
BEGIN
    PERFORM set_config('TimeZone', 'UTC', true);
    PERFORM set_config('DateStyle', 'ISO', true);

    LOCK TABLE journal_entries IN ACCESS EXCLUSIVE MODE;

    FOR r IN
        SELECT p.name, p.bound[1]::timestamptz AS lo, p.bound[2]::timestamptz AS hi,
               p.month::timestamptz AS utc_lo, (p.month + interval '1 month')::timestamptz AS utc_hi
        FROM (
            SELECT c.relname::text AS name,
                   regexp_match(pg_get_expr(c.relpartbound, c.oid), 'FROM \(''([^'']+)''\) TO \(''([^'']+)''\)') AS bound,
                   to_date(substring(c.relname from 'y([0-9]{4}m[0-9]{2})$'), 'YYYY"m"MM')::timestamp AS month
            FROM pg_inherits h
            JOIN pg_class c ON c.oid = h.inhrelid
            WHERE h.inhparent = 'public.journal_entries'::regclass
              AND c.relname ~ '^journal_entries_y[0-9]{4}m[0-9]{2}$'
        ) p
        ORDER BY p.month
    LOOP
        v_from := r.lo;
        v_to := r.hi;
        IF r.lo <> r.utc_lo AND NOT EXISTS (
            SELECT 1 FROM journal_entries
            WHERE created_at >= least(r.lo, r.utc_lo) AND created_at < greatest(r.lo, r.utc_lo)
        ) THEN
            v_from := r.utc_lo;
        END IF;
        IF r.hi <> r.utc_hi AND NOT EXISTS (
            SELECT 1 FROM journal_entries
            WHERE created_at >= least(r.hi, r.utc_hi) AND created_at < greatest(r.hi, r.utc_hi)
        ) THEN
            v_to := r.utc_hi;
        END IF;
        IF v_from <> r.lo OR v_to <> r.hi THEN
            v_names := v_names || r.name;
            v_froms := v_froms || v_from;
            v_tos := v_tos || v_to;
        END IF;
    END LOOP;

    -- Detach all before attaching any: a moved bound overlaps the old
    -- bound of its neighbour.
    FOR i IN 1 .. cardinality(v_names) LOOP
        EXECUTE format('ALTER TABLE journal_entries DETACH PARTITION %I', v_names[i]);
    END LOOP;
    FOR i IN 1 .. cardinality(v_names) LOOP
        EXECUTE format('ALTER TABLE journal_entries ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',
            v_names[i], v_froms[i], v_tos[i]);
    END LOOP;
END $$;
