-- 2026-12-21 race audit F3: a rollup worker that read a checkpoint before
-- RebuildCheckpoint repaired it must not be able to write over the repair.
--
-- The rollup write (UpsertBalanceCheckpoint) was guarded only by the
-- monotonic `last_entry_id < EXCLUDED.last_entry_id` check. Two writers do
-- not agree on what last_entry_id measures: RebuildCheckpoint stores the
-- classification's own max entry id, the rollup worker the max over every
-- classification of the (holder, currency). A worker that had read a
-- poisoned checkpoint, lost its claim and stalled could therefore finish
-- after a rebuild -- one later posting to a sibling classification was
-- enough to lift its watermark above the rebuild's -- and its
-- poisoned-base-plus-delta write passed the guard. The repair was undone
-- while checkpoint_rebuilds still recorded it as done.
--
-- Comparing watermarks cannot fix that: after the rebuild, any later
-- posting lifts a stale worker's watermark over any value the rebuild could
-- have written. What a stale worker lacks is not a watermark but the row it
-- based its arithmetic on. version is bumped by every write (rollup and
-- rebuild alike), and the rollup write now only applies when the row still
-- carries the version the worker read (postgres.RollupAdapter.UpsertCheckpoint,
-- queries/checkpoints.sql). A checkpoint is a cache of entries, so a refused
-- write only defers materialization to the next rollup; balances stay
-- correct through the delta meanwhile.
--
-- Existing rows start at 1, the value every newly inserted row gets, so "the
-- worker read no row" (expected version 0) never matches an existing row.
ALTER TABLE balance_checkpoints
    ADD COLUMN version BIGINT NOT NULL DEFAULT 1,
    ADD CONSTRAINT chk_balance_checkpoints_version_positive CHECK (version >= 1);
