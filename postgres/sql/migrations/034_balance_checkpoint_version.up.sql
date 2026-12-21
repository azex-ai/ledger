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
-- based its arithmetic on. version changes on every write (rollup and
-- rebuild alike), and the rollup write now only applies when the row still
-- carries the version the worker read (postgres.RollupAdapter.UpsertCheckpoint,
-- queries/checkpoints.sql). A checkpoint is a cache of entries, so a refused
-- write only defers materialization to the next rollup; balances stay
-- correct through the delta meanwhile.
--
-- Who assigns the version: the database, not the queries. A BEFORE INSERT
-- OR UPDATE trigger stamps every row write with nextval() of one
-- table-wide sequence, overriding whatever the statement set. Two reasons,
-- both from the review of the first cut (which bumped `version + 1` in the
-- two queries):
--
--   1. No ABA. A per-row counter restarts at 1 when a row is deleted and
--      recreated, and a worker still holding version 1 from before the
--      delete would match the new row. ledger_app holds no DELETE on this
--      table (001's grant sweep gives it SELECT, INSERT, UPDATE;
--      postgres.TestGrantCoverage_* pins that), but the owner does, and
--      migrations 016 and 022 both deleted rows here. A version drawn from
--      a sequence is never reissued, so a deleted-and-recreated row can
--      never carry a version anyone read before the delete.
--   2. Every writer bumps it, including ones that do not know the column
--      exists: the previous release's UpsertBalanceCheckpoint during a
--      rolling deploy, and any raw UPDATE. A new worker that read the row
--      before such a write is refused instead of writing over it.
--
-- Existing rows keep version 1; the sequence starts at 2, so every write
-- after this migration yields a value no existing row has. "The worker read
-- no row" (expected version 0) never matches any row.
ALTER TABLE balance_checkpoints
    ADD COLUMN version BIGINT NOT NULL DEFAULT 1,
    ADD CONSTRAINT chk_balance_checkpoints_version_positive CHECK (version >= 1);

CREATE SEQUENCE balance_checkpoint_version_seq AS BIGINT START WITH 2 MINVALUE 2;

-- SECURITY INVOKER: nextval() is checked against the writer, which is why
-- ledger_app gets USAGE on the sequence below. A trigger function itself is
-- not EXECUTE-checked when it fires, so no function grant is needed.
CREATE FUNCTION ledger_balance_checkpoint_version() RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    NEW.version := nextval('public.balance_checkpoint_version_seq');
    RETURN NEW;
END;
$$;
ALTER FUNCTION ledger_balance_checkpoint_version() OWNER TO ledger_owner;
REVOKE ALL ON FUNCTION ledger_balance_checkpoint_version() FROM PUBLIC;

CREATE TRIGGER balance_checkpoints_version
    BEFORE INSERT OR UPDATE ON balance_checkpoints
    FOR EACH ROW EXECUTE FUNCTION ledger_balance_checkpoint_version();

GRANT USAGE, SELECT ON SEQUENCE balance_checkpoint_version_seq TO ledger_app;
GRANT SELECT ON SEQUENCE balance_checkpoint_version_seq TO ledger_ro;
ALTER SEQUENCE balance_checkpoint_version_seq OWNER TO ledger_owner;
