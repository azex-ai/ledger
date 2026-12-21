-- 038: a resolved deposit_reorgs episode is FROZEN, and says what was done
-- (review-deposit R-3, 2026-12-22 follow-up; I-63).
--
-- Reopen rule. Since 035 a detection with no open row opened a new episode,
-- except for a deep reorg whose credited journal was fully reversed. Every
-- other close-out -- accepted loss, a judged false positive, a partial
-- reversal -- reopened on the very next recheck tick for as long as the
-- booking stayed inside the recheck window, although nothing had changed.
-- The rule is now about the OBSERVATION, not the ledger: a resolved row
-- keeps the tx_included it was closed on (035's compare-and-set already
-- guarantees the operator decided on exactly that conclusion), and a later
-- observation reopens the anomaly only if it differs -- the tx came back
-- after a close-out decided on "gone", or left again after one decided on
-- "back". postgres.DepositReorgStore applies it; the special case and its
-- JournalFullyReversed query are gone.
--
-- That rule is only as good as the frozen value, so the guard below makes
-- the freeze a property of the table rather than of the one writer that
-- happens to respect it today:
--
--   * INSERT: a row is born open -- resolved_at 'epoch', no resolution, no
--     disposition. A row inserted already resolved, with whatever
--     tx_included the writer liked, would otherwise become "the resolved
--     episode" a later observation is compared against.
--   * UPDATE of a resolved row: refused. tx_included, state_version,
--     resolution and disposition are the record of a decision.
--   * UPDATE of an open row: the anomaly's identity (uid, kind, booking_uid,
--     chain_id, tx_hash, journal_uid, detected_at) does not change, and the
--     update that resolves it must carry a disposition.
--
-- disposition: what the operator did (core.ReorgDisposition). Required on
-- every close-out from here on; '' on open rows and on rows closed before
-- this migration (their note is all there is). The CHECK pins the
-- vocabulary per kind and that an open row has none; the trigger, which
-- only sees new writes, is what requires one on a close-out.
--
-- Ownership / grants: the column belongs to the table (ledger_app already
-- holds SELECT, INSERT, UPDATE, 017). The guard function is owned by
-- ledger_owner, pinned to the 030 search_path form, and EXECUTE is revoked
-- from PUBLIC: a trigger function needs no EXECUTE grant to fire.

ALTER TABLE deposit_reorgs
    ADD COLUMN disposition TEXT NOT NULL DEFAULT '';

ALTER TABLE deposit_reorgs
    ADD CONSTRAINT deposit_reorgs_disposition_check CHECK (
        disposition = ''
        OR (kind = 'deep_reorg'           AND disposition IN ('reversed', 'accepted_loss', 'false_positive'))
        OR (kind = 'shallow_reorg_failed' AND disposition IN ('credited', 'false_positive'))
    ),
    ADD CONSTRAINT deposit_reorgs_open_has_no_disposition CHECK (
        resolved_at > 'epoch' OR disposition = ''
    );

CREATE FUNCTION ledger_deposit_reorgs_guard() RETURNS trigger
LANGUAGE plpgsql
SET search_path = public, pg_temp
AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.resolved_at > 'epoch' OR NEW.resolution <> '' OR NEW.disposition <> '' THEN
            RAISE EXCEPTION 'ledger: a deposit_reorgs row is born open (resolved_at epoch, no resolution, no disposition); booking %, kind % (see migration 038)', NEW.booking_uid, NEW.kind
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    IF OLD.resolved_at > 'epoch' THEN
        RAISE EXCEPTION 'ledger: deposit_reorgs row % is resolved; a closed-out episode and the conclusion it was decided on are history and do not change (see migration 038)', OLD.uid
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.uid IS DISTINCT FROM OLD.uid
       OR NEW.kind IS DISTINCT FROM OLD.kind
       OR NEW.booking_uid IS DISTINCT FROM OLD.booking_uid
       OR NEW.chain_id IS DISTINCT FROM OLD.chain_id
       OR NEW.tx_hash IS DISTINCT FROM OLD.tx_hash
       OR NEW.journal_uid IS DISTINCT FROM OLD.journal_uid
       OR NEW.detected_at IS DISTINCT FROM OLD.detected_at THEN
        RAISE EXCEPTION 'ledger: deposit_reorgs row % may not change which anomaly it records (see migration 038)', OLD.uid
            USING ERRCODE = 'check_violation';
    END IF;
    IF NEW.resolved_at > 'epoch' AND NEW.disposition = '' THEN
        RAISE EXCEPTION 'ledger: closing out deposit_reorgs row % requires a disposition (see migration 038)', OLD.uid
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION ledger_deposit_reorgs_guard() OWNER TO ledger_owner;
REVOKE ALL ON FUNCTION ledger_deposit_reorgs_guard() FROM PUBLIC;

CREATE TRIGGER deposit_reorgs_guard
    BEFORE INSERT OR UPDATE ON public.deposit_reorgs
    FOR EACH ROW EXECUTE FUNCTION ledger_deposit_reorgs_guard();

SELECT ledger_resweep_ownership();
