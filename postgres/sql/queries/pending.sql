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
SELECT
    je.account_holder,
    je.currency_id
FROM journal_entries je
JOIN journals j        ON j.id = je.journal_id
JOIN journal_types jt  ON jt.id = j.journal_type_id
JOIN classifications c ON c.id = je.classification_id
WHERE je.classification_id = sqlc.arg(pending_classification_id)::bigint
GROUP BY je.account_holder, je.currency_id
HAVING bool_or(jt.code = 'deposit_pending' AND j.created_at < sqlc.arg(cutoff)::timestamptz)
   AND SUM(ledger_signed_amount(c.normal_side, je.entry_type, je.amount))
     - SUM(CASE WHEN j.created_at >= sqlc.arg(cutoff)::timestamptz
                THEN GREATEST(ledger_signed_amount(c.normal_side, je.entry_type, je.amount), 0)
                ELSE 0 END) > 0
ORDER BY je.account_holder, je.currency_id
LIMIT 1000;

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
