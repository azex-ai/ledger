-- 037: per-deposit attribution of pending drains (review-deposit R-2,
-- 2026-12-21 race audit; root fix 2026-12-22).
--
-- Until now the pending timeout sweeper saw one fungible balance per
-- (holder, currency): ConfirmPending / CancelPending named an amount, not a
-- deposit, so every drain was charged to the oldest pending credit first.
-- A deposit that never confirmed, on a dimension whose holder kept depositing
-- and confirming inside the threshold, was never released (I-72's former
-- "liveness limit"). ConfirmPending / CancelPending now accept the uid of the
-- deposit_pending journal they settle and record it in the drain journal's
-- metadata under 'pending_journal_uid' (journals.metadata is immutable once
-- written: ledger_journals_block_arbitrary_update, migration 001). This
-- function turns a dimension's journals into per-deposit "lots" with what is
-- left of each, so the sweeper can release exactly the deposits that timed
-- out.
--
-- No table and no column change: the attribution lives on the drain journal
-- itself, and old rows (no metadata key) are read exactly as the previous
-- rule read them -- see "unnamed drains" below. Nothing to backfill.
--
-- Model, per (holder, currency, pending classification), one row per
-- journal by the net of that journal's entries on the dimension:
--
--   lot    a journal whose net is positive (AddPending's deposit_pending,
--          and any other credit -- e.g. the reversal of a confirm). Its age
--          is journals.created_at (the database clock; the entry column is
--          caller-writable, 029's note).
--   drain  a journal whose net is negative. It is NAMED to a lot when
--            * it is a deposit_confirm_pending / deposit_release_pending
--              journal whose metadata 'pending_journal_uid' is the uid of a
--              lot on the same dimension, or
--            * it is a reversal (reversal_of) of a lot -- reversing a
--              deposit drains that deposit.
--          Otherwise it is UNNAMED.
--
--   named(lot)    = LEAST(lot amount, sum of drains named to it); anything a
--                   name claims beyond the lot's amount is moved to the
--                   unnamed pool instead of being lost.
--   open(lot)     = amount - named(lot)        -- the deposit's own unsettled amount
--   unnamed       = all drains - sum of named
--   remaining(lot)= open(lot) minus the unnamed pool charged to lots oldest
--                   first (created_at, id)
--
-- Sum of remaining = the dimension's balance whenever the balance is not
-- negative, so a release of remaining amounts can never exceed the balance.
-- Unnamed drains are charged oldest-first, so a lot younger than any cutoff
-- keeps everything except what names it and what the unnamed pool could not
-- place on anything older: with no names at all this is exactly the previous
-- "balance - what fresh journals added" rule (I-72), and every pre-037 drain
-- is unnamed.
--
-- last_entry_id (same on every row) is the dimension's newest entry, read in
-- the same snapshot: the sweeper keys and compare-and-sets on it.
-- last_unnamed_at (same on every row) is when the newest unnamed drain was
-- posted ('-infinity' if none): an unnamed drain inside the threshold may
-- really have settled a fresh deposit while being charged to an old one,
-- which is the only way an old deposit can still be hidden from the sweeper
-- (ListPendingExpiryBlocked).
--
-- STABLE, SECURITY INVOKER, search_path pinned like every function here
-- (030). EXECUTE for ledger_app (the sweeper, ConfirmPending/CancelPending's
-- check) and ledger_ro (ledger-cli `pending blocked`, which reads through it);
-- function_acl_test.go's whitelist lists both.
CREATE FUNCTION ledger_pending_lots(p_holder bigint, p_currency bigint, p_classification bigint)
RETURNS TABLE (
    journal_id    bigint,
    journal_uid   uuid,
    created_at    timestamptz,
    is_deposit    boolean,
    amount        numeric,
    named         numeric,
    open_amount   numeric,
    remaining     numeric,
    last_entry_id bigint,
    last_unnamed_at timestamptz
)
LANGUAGE sql
STABLE
SET search_path = public, pg_temp
AS $$
WITH per_journal AS (
    SELECT j.id, j.uid, j.created_at, jt.code, j.reversal_of,
           j.metadata->>'pending_journal_uid' AS target_uid,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount)) AS net,
           MAX(je.id) AS max_entry_id
    FROM journal_entries je
    JOIN journals j        ON j.id = je.journal_id
    JOIN journal_types jt  ON jt.id = j.journal_type_id
    JOIN classifications c ON c.id = je.classification_id
    WHERE je.account_holder    = p_holder
      AND je.currency_id       = p_currency
      AND je.classification_id = p_classification
    GROUP BY j.id, j.uid, j.created_at, jt.code, j.reversal_of, j.metadata->>'pending_journal_uid'
), lots AS (
    SELECT * FROM per_journal WHERE net > 0
), drains AS (
    SELECT d.id, d.created_at, -d.net AS amount,
           COALESCE(
               (SELECT l.id FROM lots l
                 WHERE d.code IN ('deposit_confirm_pending', 'deposit_release_pending')
                   AND l.uid::text = d.target_uid),
               (SELECT l.id FROM lots l WHERE l.id = d.reversal_of)
           ) AS target_id
    FROM per_journal d
    WHERE d.net < 0
), named AS (
    SELECT target_id, SUM(amount) AS named
    FROM drains
    WHERE target_id IS NOT NULL
    GROUP BY target_id
), lot_open AS (
    SELECT l.id, l.uid, l.created_at, l.code = 'deposit_pending' AS is_deposit,
           l.net AS amount,
           LEAST(l.net, COALESCE(n.named, 0)) AS named
    FROM lots l
    LEFT JOIN named n ON n.target_id = l.id
), pool AS (
    SELECT (SELECT COALESCE(SUM(amount), 0) FROM drains)
         - (SELECT COALESCE(SUM(named), 0) FROM lot_open) AS unnamed,
           (SELECT COALESCE(MAX(max_entry_id), 0) FROM per_journal) AS last_entry_id,
           (SELECT COALESCE(MAX(created_at), '-infinity'::timestamptz) FROM drains WHERE target_id IS NULL) AS last_unnamed_at
), fifo AS (
    SELECT lo.*, lo.amount - lo.named AS open_amount,
           COALESCE(SUM(lo.amount - lo.named) OVER (
               ORDER BY lo.created_at, lo.id
               ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING), 0) AS before_open
    FROM lot_open lo
)
SELECT f.id, f.uid, f.created_at, f.is_deposit, f.amount, f.named, f.open_amount,
       f.open_amount - LEAST(f.open_amount, GREATEST(p.unnamed - f.before_open, 0)),
       p.last_entry_id, p.last_unnamed_at
FROM fifo f
CROSS JOIN pool p
ORDER BY f.created_at, f.id
$$;

REVOKE ALL ON FUNCTION ledger_pending_lots(bigint, bigint, bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION ledger_pending_lots(bigint, bigint, bigint) TO ledger_app, ledger_ro;

SELECT ledger_resweep_ownership();
