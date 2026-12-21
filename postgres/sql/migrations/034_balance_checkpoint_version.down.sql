-- Reverses 034. The previous release's rollup write is guarded by the
-- monotonic last_entry_id check alone, which lets a stale rollup worker undo
-- a RebuildCheckpoint (the F3 defect included).
DROP TRIGGER IF EXISTS balance_checkpoints_version ON balance_checkpoints;
DROP FUNCTION IF EXISTS ledger_balance_checkpoint_version();
DROP SEQUENCE IF EXISTS balance_checkpoint_version_seq;
ALTER TABLE balance_checkpoints
    DROP CONSTRAINT IF EXISTS chk_balance_checkpoints_version_positive,
    DROP COLUMN IF EXISTS version;
