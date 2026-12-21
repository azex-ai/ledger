-- 035: a deposit_reorgs row is one EPISODE of an anomaly, not the anomaly's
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
-- history.
--
-- The other half of the fix is ResolveDepositReorg refusing a close-out
-- decided on a view the recheck has since overturned. What it compares is
-- the row's OBSERVATION STATE, not last_seen_at:
--
--   tx_included      -- the latest observed conclusion: is the anomaly's
--                       transaction on the canonical chain. Both kinds open on
--                       a miss, so a new episode starts FALSE.
--   state_version    -- changes only when tx_included flips (and is set when
--                       the episode opens). Drawn from its own sequence, so a
--                       value names one (episode, conclusion) pair across the
--                       whole table: a new episode never reuses the version an
--                       operator copied from an older one.
--   state_changed_at -- when that flip was recorded (for the operator; the
--                       compare-and-set uses state_version).
--
-- last_seen_at keeps advancing on every tick that still observes the
-- anomaly ("still true" vs "nobody looked"), but that is the same fact seen
-- again, not new evidence: comparing on it refused nearly every close-out
-- under normal operation (review-deposit R-1), because the recheck bumps an
-- open row every interval. A repeated observation leaves state_version alone.
--
-- Existing rows (before this migration only the open-time miss was
-- recorded): tx_included FALSE, state_changed_at = detected_at, and a fresh
-- state_version each. The recheck records any later flip on the next tick.
--
-- Ownership / grants: the indexes belong to the table, and ledger_app
-- already holds SELECT, INSERT, UPDATE on it (017). The new sequence gets the
-- same grants as deposit_reorgs_id_seq (INSERT's default and the flip UPDATE
-- both call nextval), and the trailing resweep hands it to ledger_owner.

DROP INDEX IF EXISTS uq_deposit_reorgs_booking_kind;

CREATE UNIQUE INDEX uq_deposit_reorgs_booking_kind_open
    ON deposit_reorgs (booking_uid, kind)
    WHERE resolved_at <= 'epoch';

-- Lookups of an anomaly's history (every episode of one booking/kind), and
-- RecordDepositReorg's "was this closed out before" probe.
CREATE INDEX idx_deposit_reorgs_booking_kind
    ON deposit_reorgs (booking_uid, kind, id);

CREATE SEQUENCE deposit_reorgs_state_version_seq;

ALTER TABLE deposit_reorgs
    ADD COLUMN tx_included      BOOLEAN     NOT NULL DEFAULT FALSE,
    ADD COLUMN state_version    BIGINT      NOT NULL DEFAULT nextval('deposit_reorgs_state_version_seq'),
    ADD COLUMN state_changed_at TIMESTAMPTZ NOT NULL DEFAULT now();

UPDATE deposit_reorgs SET state_changed_at = detected_at;

GRANT USAGE, SELECT ON public.deposit_reorgs_state_version_seq TO ledger_app;
GRANT SELECT ON public.deposit_reorgs_state_version_seq TO ledger_ro;

SELECT ledger_resweep_ownership();
