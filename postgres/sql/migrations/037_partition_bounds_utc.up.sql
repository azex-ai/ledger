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
-- overlap above at its next month. So move its bounds to UTC midnight. On a
-- database built in UTC the block below returns at once and locks nothing.
--
-- A month is detached and attached again with its new bounds (ATTACH checks
-- every row against them); its rows stay in it. A bound stays where it is when
-- an entry of a month lies between it and UTC midnight, because that entry
-- would have to change partition. Consecutive months meet afterwards in every
-- case. Entries that a gap had sent to the default partition are written again
-- through the parent, as ledger_rebalance_default_partition does, and land in
-- their months.
--
-- The last bound decides whether the next month fits. It is months ahead of
-- now() unless the horizon has lapsed; RUNBOOK §11 has the query that lists
-- bounds left behind.
--
-- Locks. Re-attaching a month locks journal_entries and, for its foreign keys,
-- journals, currencies and classifications. Open transactions hold those in no
-- single order (a posting writes journals first, a balance check reads
-- journal_entries first), so no order of ours is safe while waiting. All four
-- are taken up front, and an attempt that does not get them soon lets go of
-- them again, before the other side's deadlock check (deadlock_timeout, 1 s by
-- default) can fire. Every tenth attempt waits longer than that: it is also
-- what makes PostgreSQL cancel an autovacuum that is in the way.
--
-- journals is first because postings are most of the traffic and start there:
-- while we wait for one, we hold nothing it still needs. With the reference
-- tables first, six connections posting without a pause kept the migration
-- waiting 10 to 41 s and some postings deadlocked; in this order, 0.2 s and
-- none.
DO $$
DECLARE
    v_attempts CONSTANT int := 120; -- about two minutes
    v_names text[] := '{}';
    v_froms timestamptz[] := '{}';
    v_tos   timestamptz[] := '{}';
    v_from  timestamptz;
    v_to    timestamptz;
    v_last_month timestamp;
    v_last_to    timestamptz;
    v_stranded   boolean;
    v_timeout    text := current_setting('lock_timeout');
    r       record;
    i       int;
BEGIN
    PERFORM set_config('TimeZone', 'UTC', true);
    PERFORM set_config('DateStyle', 'ISO', true);

    IF NOT EXISTS (
        SELECT 1
        FROM pg_inherits h
        JOIN pg_class c ON c.oid = h.inhrelid
        WHERE h.inhparent = 'public.journal_entries'::regclass
          AND c.relname ~ '^journal_entries_y[0-9]{4}m[0-9]{2}$'
          AND pg_get_expr(c.relpartbound, c.oid) !~ '-01 00:00:00\+00''\) TO \(''[0-9-]+-01 00:00:00\+00''\)$'
    ) THEN
        RETURN;
    END IF;

    FOR i IN 1 .. v_attempts LOOP
        BEGIN
            PERFORM set_config('lock_timeout', CASE WHEN i % 10 = 0 THEN '2s' ELSE '500ms' END, true);
            LOCK TABLE journals, journal_entries, currencies, classifications IN ACCESS EXCLUSIVE MODE;
            EXIT;
        EXCEPTION WHEN lock_not_available OR deadlock_detected THEN
            IF i = v_attempts THEN
                RAISE EXCEPTION 'ledger: migration 037 could not lock journal_entries, journals, currencies and classifications in % attempts', v_attempts
                    USING ERRCODE = 'lock_not_available',
                          HINT = 'Nothing was applied. End the long transactions on these tables (pg_stat_activity), clear the dirty mark (schema_migrations back to version 36, dirty false) and migrate again. docs/RUNBOOK.md section 11.';
            END IF;
        END;
        PERFORM pg_sleep(0.2);
    END LOOP;
    PERFORM set_config('lock_timeout', v_timeout, true);

    FOR r IN
        SELECT p.name, p.month, p.bound[1]::timestamptz AS lo, p.bound[2]::timestamptz AS hi,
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
              AND tableoid <> 'public.journal_entries_default'::regclass
        ) THEN
            v_from := r.utc_lo;
        END IF;
        IF r.hi <> r.utc_hi AND NOT EXISTS (
            SELECT 1 FROM journal_entries
            WHERE created_at >= least(r.hi, r.utc_hi) AND created_at < greatest(r.hi, r.utc_hi)
              AND tableoid <> 'public.journal_entries_default'::regclass
        ) THEN
            v_to := r.utc_hi;
        END IF;
        -- Both bounds of a gap had to stay: this month takes the gap.
        IF v_last_month = r.month - interval '1 month' AND v_from > v_last_to THEN
            v_from := v_last_to;
        END IF;
        v_last_month := r.month;
        v_last_to := v_to;
        IF v_from <> r.lo OR v_to <> r.hi THEN
            v_names := v_names || r.name;
            v_froms := v_froms || v_from;
            v_tos := v_tos || v_to;
        END IF;
    END LOOP;

    -- A month cannot be attached over rows of the default partition: set them
    -- aside meanwhile.
    SELECT EXISTS (SELECT 1 FROM journal_entries_default) INTO v_stranded;
    IF v_stranded THEN
        CREATE TABLE ledger_037_stranded AS SELECT * FROM journal_entries_default;
        TRUNCATE journal_entries_default;
    END IF;

    -- Detach all before attaching any: a moved bound overlaps the old
    -- bound of its neighbour.
    FOR i IN 1 .. cardinality(v_names) LOOP
        EXECUTE format('ALTER TABLE journal_entries DETACH PARTITION %I', v_names[i]);
    END LOOP;
    FOR i IN 1 .. cardinality(v_names) LOOP
        EXECUTE format('ALTER TABLE journal_entries ATTACH PARTITION %I FOR VALUES FROM (%L) TO (%L)',
            v_names[i], v_froms[i], v_tos[i]);
    END LOOP;

    IF v_stranded THEN
        INSERT INTO journal_entries SELECT * FROM ledger_037_stranded;
        DROP TABLE ledger_037_stranded;
    END IF;
END $$;
