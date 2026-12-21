-- 2026-12-21 race audit F2: the active period-close line follows commit
-- order, not transaction start order.
--
-- GetActivePeriodClose, ListPeriodCloses and PeriodCloseViolations now order
-- period_closes by id (queries/periods.sql). Every close inserts under the
-- exclusive period-close barrier, which is held until COMMIT, so id --
-- assigned by nextval() at INSERT, inside that barrier -- is commit order.
-- They used to order by created_at, which defaulted to now(): the START of
-- the closing transaction. A ClosePeriod composed into a RunInTx that began
-- before a concurrent close and committed after it therefore appended a line
-- that never became active, while the caller was told the period was closed.
--
-- created_at stays as a display column. Its default becomes clock_timestamp()
-- so it records when the line was inserted -- under the barrier, i.e. the
-- moment the close stopped admitting writers -- rather than when the
-- surrounding transaction happened to begin. That is also the better
-- reference point for PeriodCloseViolations' "written after the close"
-- predicate: with now(), a journal that committed legitimately before a
-- RunInTx close took the barrier, but whose transaction began after the
-- RunInTx did, compared as written after the close and was reported.
--
-- Existing rows are not rewritten (period_closes is append-only and guarded
-- against UPDATE). Rows written since the period-close barrier existed got
-- their ids under it, so for them id order already is commit order. Rows
-- written before the barrier did not: two closes that overlapped back then
-- may have ids in either order. So this migration does not assume the switch
-- is harmless; it checks. If the newest row by the old ordering (created_at
-- DESC, id DESC -- exactly the pre-033 GetActivePeriodClose) and the newest
-- row by the new ordering (id DESC) carry different close_before values, the
-- active close line would change at deploy time with nothing to say so, and
-- neither ordering can be trusted to know which line the operator meant.
-- The migration refuses instead (review of the F2 fix, B-3). RAISE NOTICE
-- would not do: Migrate's connection does not surface notices, so a notice
-- would be exactly the silent change being guarded against.
--
-- The block runs first, and the whole file is one implicit transaction
-- (golang-migrate sends it as a single simple-protocol query), so a refusal
-- leaves nothing applied. golang-migrate still records version 33 as dirty;
-- docs/RUNBOOK.md §22 has the pre-deploy query that makes the refusal
-- avoidable and the recovery if it happens. Equal close_before values are
-- not refused: the active line's value, which is all any write path reads,
-- does not change.
DO $$
DECLARE
    by_commit  period_closes%ROWTYPE;
    by_started period_closes%ROWTYPE;
BEGIN
    SELECT * INTO by_commit  FROM period_closes ORDER BY id DESC LIMIT 1;
    SELECT * INTO by_started FROM period_closes ORDER BY created_at DESC, id DESC LIMIT 1;
    IF by_commit.id IS NOT NULL AND by_commit.close_before <> by_started.close_before THEN
        RAISE EXCEPTION 'ledger: migration 033 would change the active period-close line from % (period_closes id %, uid %, created_at %) to % (id %, uid %, created_at %)',
            by_started.close_before, by_started.id, by_started.uid, by_started.created_at,
            by_commit.close_before, by_commit.id, by_commit.uid, by_commit.created_at
            USING HINT = 'Nothing was applied. Decide which close line should be in force and append it with ClosePeriod on the release you are running now -- a new line is the newest under both orderings -- then clear the dirty mark (schema_migrations back to version 32, dirty false) and migrate again. docs/RUNBOOK.md section 22.';
    END IF;
END
$$;

--
-- idx_period_closes_created only ever served the created_at ordering; the
-- primary key serves ORDER BY id DESC.
ALTER TABLE period_closes ALTER COLUMN created_at SET DEFAULT clock_timestamp();

DROP INDEX IF EXISTS idx_period_closes_created;
