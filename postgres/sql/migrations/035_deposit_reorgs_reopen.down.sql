-- Reverses 035: back to one row per (booking_uid, kind) for its whole life.
--
-- Fails -- deliberately -- once any (booking, kind) has more than one
-- episode on record: the old unique index cannot hold them, and deleting
-- resolved episodes to make it fit would destroy the operators' close-out
-- notes (product data is never deleted). Merge or archive those rows by hand
-- first if a rollback past 035 is really wanted.

ALTER TABLE deposit_reorgs
    DROP COLUMN IF EXISTS state_changed_at,
    DROP COLUMN IF EXISTS state_version,
    DROP COLUMN IF EXISTS tx_included;
DROP SEQUENCE IF EXISTS deposit_reorgs_state_version_seq;

DROP INDEX IF EXISTS idx_deposit_reorgs_booking_kind;
DROP INDEX IF EXISTS uq_deposit_reorgs_booking_kind_open;

CREATE UNIQUE INDEX uq_deposit_reorgs_booking_kind ON deposit_reorgs (booking_uid, kind);
