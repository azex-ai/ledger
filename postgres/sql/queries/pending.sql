-- name: GetJournalTypeIDByCode :one
-- Returns the journal_type_id for the given code.  Used by PendingStore to
-- resolve template journal types without a round-trip through the template engine.
SELECT id FROM journal_types WHERE code = $1 AND is_active = TRUE;

-- name: ListPendingExpiryCandidates :many
-- Returns at most 1000 (holder, currency) pending dimensions that still hold
-- STALE pending money: money that, attributing every drain (confirm, cancel,
-- reversal) to the oldest pending credit first, arrived before :cutoff.
--
--   stale = pending balance - what journals created at/after :cutoff added
--
-- That is the most the timeout sweeper may release without touching a
-- deposit still inside its validity window (F7, 2026-12-21 race audit): a
-- fresh credit is protected in full however the drains were really meant.
-- A dimension is considered only if it has at least one deposit_pending
-- journal older than :cutoff, so the sweeper's scope stays the pending
-- deposits it has always owned.
--
-- Filtering on stale > 0 HERE, not in Go, is what keeps "call until 0 is
-- returned" meaningful: drained dimensions never occupy the 1000 slots, so a
-- dimension that still needs sweeping cannot be starved behind ones that do
-- not. Every figure is summed from journal_entries (I-64); balance_checkpoints
-- is not read.
--
-- Shape (review-deposit R-4): the first version grouped every pending entry
-- joined to journals, which no index served -- each call scanned the whole
-- of journal_entries and the whole of journals. Now: balances from the
-- pending classification's entries alone (migration 036's index), the
-- freshness term from recent journals alone, and the deposit scope as a
-- per-dimension probe. See fix-deposit-2/report.md for the plans.
WITH bal AS (
    -- Every pending dimension's balance. Read through
    -- idx_entries_classification_account (migration 036), so this touches the
    -- pending classification's entries only -- not the whole of
    -- journal_entries, and not journals at all.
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
           SUM(GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0)) AS fresh_increase,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount))              AS fresh_net
    FROM journals j
    JOIN journal_entries je ON je.journal_id = j.id
    JOIN classifications c  ON c.id = je.classification_id
    WHERE j.created_at >= sqlc.arg(cutoff)::timestamptz
      AND je.classification_id = sqlc.arg(pending_classification_id)::bigint
    GROUP BY je.account_holder, je.currency_id
), dims AS (
    SELECT b.account_holder, b.currency_id, b.balance,
           COALESCE(f.fresh_increase, 0) AS fresh_increase,
           COALESCE(f.fresh_net, 0)      AS fresh_net
    FROM bal b
    LEFT JOIN fresh f ON f.account_holder = b.account_holder AND f.currency_id = b.currency_id
)
SELECT d.account_holder, d.currency_id
FROM dims d
CROSS JOIN LATERAL (
    -- Scope: the sweeper owns pending DEPOSITS. One deposit_pending journal
    -- older than :cutoff on the dimension is enough; LIMIT 1 keeps this a
    -- per-dimension probe (idx_entries_account_id + journals_pkey) over the
    -- few dimensions that passed the filter, instead of a semi-join over
    -- every journal.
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
WHERE d.balance - d.fresh_increase > 0
ORDER BY d.account_holder, d.currency_id
LIMIT 1000;

-- name: ListPendingExpiryBlocked :many
-- The timeout sweeper's blind spot, made visible (review-deposit R-2).
-- Dimensions that held pending money at :cutoff, still hold pending money,
-- and yet have nothing the sweeper may release:
--
--   held_at_cutoff = balance - net change by journals created at/after :cutoff  > 0
--   balance > 0
--   stale = balance - fresh_increase <= 0
--
-- Pending is fungible per dimension (ConfirmPending / CancelPending name an
-- amount, not a deposit), so the sweeper charges every drain to the oldest
-- credit first. A deposit that never confirms, on a dimension that keeps
-- receiving deposits confirmed within :threshold, is then never stale: the
-- fresh deposits' confirmations are charged to it, while the fresh deposits
-- themselves stay protected. This lists those dimensions;
-- LEAST(balance, held_at_cutoff) is the most that can be stuck. A dimension
-- whose old deposit confirmed only after :cutoff also matches until that
-- confirmation is older than :threshold -- so alert on a dimension that stays
-- listed for longer than :threshold, not on one sighting. Same scope and
-- I-64 sourcing as ListPendingExpiryCandidates; at most 1000 rows.
WITH bal AS (
    -- Every pending dimension's balance. Read through
    -- idx_entries_classification_account (migration 036), so this touches the
    -- pending classification's entries only -- not the whole of
    -- journal_entries, and not journals at all.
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
           SUM(GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0)) AS fresh_increase,
           SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount))              AS fresh_net
    FROM journals j
    JOIN journal_entries je ON je.journal_id = j.id
    JOIN classifications c  ON c.id = je.classification_id
    WHERE j.created_at >= sqlc.arg(cutoff)::timestamptz
      AND je.classification_id = sqlc.arg(pending_classification_id)::bigint
    GROUP BY je.account_holder, je.currency_id
), dims AS (
    SELECT b.account_holder, b.currency_id, b.balance,
           COALESCE(f.fresh_increase, 0) AS fresh_increase,
           COALESCE(f.fresh_net, 0)      AS fresh_net
    FROM bal b
    LEFT JOIN fresh f ON f.account_holder = b.account_holder AND f.currency_id = b.currency_id
)
SELECT d.account_holder, d.currency_id, d.balance::numeric AS balance,
       (d.balance - d.fresh_net)::numeric AS held_at_cutoff
FROM dims d
CROSS JOIN LATERAL (
    -- Scope: the sweeper owns pending DEPOSITS. One deposit_pending journal
    -- older than :cutoff on the dimension is enough; LIMIT 1 keeps this a
    -- per-dimension probe (idx_entries_account_id + journals_pkey) over the
    -- few dimensions that passed the filter, instead of a semi-join over
    -- every journal.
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
WHERE d.balance > 0
  AND d.balance - d.fresh_net > 0
  AND d.balance - d.fresh_increase <= 0
ORDER BY d.account_holder, d.currency_id
LIMIT 1000;

-- name: PendingExpiryCutoff :one
-- now() - :threshold on the DATABASE clock, the clock journals.created_at is
-- stamped with (review-deposit R-6): an application clock skewed against the
-- database used to shift the expiry boundary by the skew. Read once per
-- sweep; every query of that sweep uses the same value.
SELECT (now() - sqlc.arg(threshold_micros)::bigint * interval '1 microsecond')::timestamptz AS cutoff;

-- name: GetPendingExpiryState :one
-- One pending dimension's figures for the timeout sweeper, summed from
-- journal_entries alone (I-64):
--
--   balance        -- the pending balance
--   fresh_increase -- what journals created at/after :cutoff added to it
--   last_entry_id  -- the newest entry on the dimension
--
-- The sweeper reads this twice: once without locks to size and key the
-- release, and again under the dimension's balance lock as a compare-and-set
-- -- any entry posted in between moves last_entry_id, and the release is
-- skipped for this round instead of being applied to a state it was not
-- computed from. The expiry idempotency key embeds last_entry_id, so each
-- release is keyed by the exact state it drained and the next state gets a
-- new key (the old key, derived from the oldest deposit_pending journal,
-- never changed and froze the dimension after its first expiry).
SELECT
    COALESCE(SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount)), 0)::numeric AS balance,
    COALESCE(SUM(CASE WHEN j.created_at >= sqlc.arg(cutoff)::timestamptz
                      THEN GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0)
                      ELSE 0 END), 0)::numeric AS fresh_increase,
    COALESCE(MAX(je.id), 0)::bigint AS last_entry_id
FROM journal_entries je
JOIN journals j        ON j.id = je.journal_id
JOIN classifications c ON c.id = je.classification_id
WHERE je.account_holder    = sqlc.arg(account_holder)::bigint
  AND je.currency_id       = sqlc.arg(currency_id)::bigint
  AND je.classification_id = sqlc.arg(pending_classification_id)::bigint;
