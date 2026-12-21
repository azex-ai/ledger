-- 033: a deposit_reorgs row is one EPISODE of an anomaly, not the anomaly's
-- whole life (F5, 2026-12-21 race audit, db-concurrency/report.md).
--
-- 017 made (booking_uid, kind) unique across every row, open or resolved, so
-- a detection arriving after an operator's close-out could only bump
-- last_seen_at on the closed row. Two ways that swallowed a live anomaly:
--
--   * on-call resolved a deep reorg as a false alarm (the tx had come back),
--     the tx then left the chain again, and the recheck's detection landed
--     on the resolved row -- HasOpenReorg / ListOpenReorgs never saw it, and
--     once the booking was outside the recheck window nothing looked again;
--   * the same with the two writes concurrent: the recheck observed the
--     anomaly while the operator resolved from an older view.
--
-- Uniqueness now covers OPEN rows only: at most one open row per
-- (booking, kind), any number of resolved ones. A detection with no open
-- row opens a new one (postgres.DepositReorgStore.RecordReorg decides when a
-- detection after a close-out is a new episode -- see the RecordDepositReorg
-- query), and the operator's resolved row and note stay untouched as
-- history. ResolveDepositReorg's other half of the fix -- refusing a
-- close-out decided on a view the recheck has since overtaken -- needs no
-- schema change.
--
-- Ownership / grants: unchanged. Indexes belong to the table, and ledger_app
-- already holds SELECT, INSERT, UPDATE on it (017).

DROP INDEX IF EXISTS uq_deposit_reorgs_booking_kind;

CREATE UNIQUE INDEX uq_deposit_reorgs_booking_kind_open
    ON deposit_reorgs (booking_uid, kind)
    WHERE resolved_at <= 'epoch';

-- Lookups of an anomaly's history (every episode of one booking/kind), and
-- RecordDepositReorg's "was this closed out before" probe.
CREATE INDEX idx_deposit_reorgs_booking_kind
    ON deposit_reorgs (booking_uid, kind, id);
