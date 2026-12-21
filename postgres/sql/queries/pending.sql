-- name: GetJournalTypeIDByCode :one
-- Returns the journal_type_id for the given code.  Used by PendingStore to
-- resolve template journal types without a round-trip through the template engine.
SELECT id FROM journal_types WHERE code = $1 AND is_active = TRUE;

-- name: ListPendingExpiryCandidates :many
-- Returns at most 1000 (holder, currency) pending dimensions with at least
-- one lot the timeout sweeper may release: a pending credit created before
-- :cutoff with something left of it (ledger_pending_lots, migration 037 --
-- I-72). What is left of a deposit is its amount minus the drains that name
-- it, minus the unnamed drains charged to the oldest lots first, so a credit
-- created at/after :cutoff is never what this finds, and a deposit that never
-- confirmed is found however many deposits after it were confirmed by name.
--
-- A dimension is considered only if it has a positive pending balance and at
-- least one deposit_pending journal older than :cutoff, so the sweeper's
-- scope stays the pending deposits it has always owned.
--
-- Filtering on "has a releasable lot" HERE, not in Go, is what keeps "call
-- until 0 is returned" meaningful: drained dimensions never occupy the 1000
-- slots, so a dimension that still needs sweeping cannot be starved behind
-- ones that do not. Every figure is summed from journal_entries (I-64);
-- balance_checkpoints is not read.
--
-- Shape (review-deposit R-4): balances from the pending classification's
-- entries alone (migration 036's index); the deposit scope and the lot
-- computation are per-dimension probes over the dimensions with a positive
-- balance (idx_entries_account_id + journals_pkey).
WITH bal AS (
    SELECT je.account_holder, je.currency_id,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount)) AS balance
    FROM journal_entries je
    JOIN classifications c ON c.id = je.classification_id
    WHERE je.classification_id = sqlc.arg(pending_classification_id)::bigint
    GROUP BY je.account_holder, je.currency_id
)
SELECT b.account_holder, b.currency_id
FROM bal b
CROSS JOIN LATERAL (
    -- Scope: the sweeper owns pending DEPOSITS. LIMIT 1 keeps this a
    -- per-dimension probe instead of a semi-join over every journal.
    SELECT 1
    FROM journal_entries e2
    JOIN journals j2      ON j2.id = e2.journal_id
    JOIN journal_types jt ON jt.id = j2.journal_type_id
    WHERE e2.account_holder    = b.account_holder
      AND e2.currency_id       = b.currency_id
      AND e2.classification_id = sqlc.arg(pending_classification_id)::bigint
      AND jt.code = 'deposit_pending'
      AND j2.created_at < sqlc.arg(cutoff)::timestamptz
    LIMIT 1
) old_deposit
CROSS JOIN LATERAL (
    SELECT 1
    FROM ledger_pending_lots(b.account_holder, b.currency_id, sqlc.arg(pending_classification_id)::bigint) l
    WHERE l.created_at < sqlc.arg(cutoff)::timestamptz
      AND l.remaining > 0
    LIMIT 1
) releasable
WHERE b.balance > 0
ORDER BY b.account_holder, b.currency_id
LIMIT 1000;

-- name: ListPendingExpiryBlocked :many
-- What the timeout sweeper still cannot release (review-deposit R-2):
-- dimensions that held pending money at :cutoff, still hold pending money,
-- and yet have no lot older than :cutoff with anything left of it:
--
--   held_at_cutoff = balance - net change by journals created at/after :cutoff  > 0
--   balance > 0
--   no ledger_pending_lots row with created_at < :cutoff and remaining > 0
--   an unnamed drain was posted at/after :cutoff (last_unnamed_at)
--
-- Since migration 037 this arises only from drains that do not name the
-- deposit they settle (ConfirmPending / CancelPending without
-- PendingJournalUID, or a template / journal posted directly): those are
-- charged to the oldest lot first, so a deposit that never confirms, on a
-- dimension whose later deposits are confirmed WITHOUT naming them, is
-- charged with their confirmations -- and only an unnamed drain posted at or
-- after :cutoff can have belonged to a deposit younger than it, so a
-- dimension whose drains since :cutoff all named their deposit is not listed
-- (the sweeper's own releases name theirs). LEAST(balance, held_at_cutoff)
-- bounds what can be stuck. A dimension whose old deposit confirmed only after
-- :cutoff also matches until that confirmation is older than :threshold --
-- alert on a dimension that stays listed longer than :threshold, not on one
-- sighting. Same scope and I-64 sourcing as ListPendingExpiryCandidates; at
-- most 1000 rows.
WITH bal AS (
    SELECT je.account_holder, je.currency_id,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount)) AS balance
    FROM journal_entries je
    JOIN classifications c ON c.id = je.classification_id
    WHERE je.classification_id = sqlc.arg(pending_classification_id)::bigint
    GROUP BY je.account_holder, je.currency_id
), fresh AS (
    -- What journals created at/after :cutoff did to each dimension. Driven
    -- from idx_journals_created, so it reads the recent journals only.
    -- journals.created_at, not journal_entries.created_at: the entry column
    -- is caller-writable (029's note), the journal column is not.
    SELECT je.account_holder, je.currency_id,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount)) AS fresh_net
    FROM journals j
    JOIN journal_entries je ON je.journal_id = j.id
    JOIN classifications c  ON c.id = je.classification_id
    WHERE j.created_at >= sqlc.arg(cutoff)::timestamptz
      AND je.classification_id = sqlc.arg(pending_classification_id)::bigint
    GROUP BY je.account_holder, je.currency_id
), dims AS (
    SELECT b.account_holder, b.currency_id, b.balance,
           COALESCE(f.fresh_net, 0) AS fresh_net
    FROM bal b
    LEFT JOIN fresh f ON f.account_holder = b.account_holder AND f.currency_id = b.currency_id
    WHERE b.balance > 0
      AND b.balance - COALESCE(f.fresh_net, 0) > 0
)
SELECT d.account_holder, d.currency_id, d.balance::numeric AS balance,
       (d.balance - d.fresh_net)::numeric AS held_at_cutoff
FROM dims d
CROSS JOIN LATERAL (
    SELECT 1
    FROM journal_entries e2
    JOIN journals j2      ON j2.id = e2.journal_id
    JOIN journal_types jt ON jt.id = j2.journal_type_id
    WHERE e2.account_holder    = d.account_holder
      AND e2.currency_id       = d.currency_id
      AND e2.classification_id = sqlc.arg(pending_classification_id)::bigint
      AND jt.code = 'deposit_pending'
      AND j2.created_at < sqlc.arg(cutoff)::timestamptz
    LIMIT 1
) old_deposit
CROSS JOIN LATERAL (
    SELECT bool_or(l.created_at < sqlc.arg(cutoff)::timestamptz AND l.remaining > 0) AS releasable,
           max(l.last_unnamed_at) AS last_unnamed_at
    FROM ledger_pending_lots(d.account_holder, d.currency_id, sqlc.arg(pending_classification_id)::bigint) l
) lots
WHERE NOT COALESCE(lots.releasable, FALSE)
  AND lots.last_unnamed_at >= sqlc.arg(cutoff)::timestamptz
ORDER BY d.account_holder, d.currency_id
LIMIT 1000;

-- name: PendingExpiryCutoff :one
-- now() - :threshold on the DATABASE clock, the clock journals.created_at is
-- stamped with (review-deposit R-6): an application clock skewed against the
-- database used to shift the expiry boundary by the skew. Read once per
-- sweep; every query of that sweep uses the same value.
SELECT (now() - sqlc.arg(threshold_micros)::bigint * interval '1 microsecond')::timestamptz AS cutoff;

-- name: ListPendingLots :many
-- One pending dimension's lots, oldest first (ledger_pending_lots,
-- migration 037): every journal that credited the dimension, with what is
-- left of it. One statement, one snapshot, so last_entry_id (the newest entry
-- on the dimension, the same on every row) describes exactly the state the
-- lots were computed from.
--
-- Read three ways: by the timeout sweeper without locks, to size and key a
-- release; by the sweeper again under the dimension's balance lock, as a
-- compare-and-set (anything posted in between moves last_entry_id); and by
-- ConfirmPending / CancelPending under the same lock, to check a named
-- deposit's open amount.
SELECT l.journal_id::bigint       AS journal_id,
       l.journal_uid::uuid        AS journal_uid,
       l.created_at::timestamptz  AS created_at,
       l.is_deposit::boolean      AS is_deposit,
       l.amount::numeric          AS amount,
       l.open_amount::numeric     AS open_amount,
       l.remaining::numeric       AS remaining,
       l.last_entry_id::bigint    AS last_entry_id
FROM ledger_pending_lots(sqlc.arg(account_holder)::bigint, sqlc.arg(currency_id)::bigint, sqlc.arg(pending_classification_id)::bigint) l
ORDER BY l.created_at, l.journal_id;
