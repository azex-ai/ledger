-- Reverses 038. Drops the freeze guard and the disposition column -- and
-- with it the machine-readable record of what each close-out did (the
-- free-text resolution note stays). The reopen rule in
-- postgres.DepositReorgStore needs neither to run, but without the guard a
-- resolved row's tx_included is only as frozen as every writer is careful.

DROP TRIGGER IF EXISTS deposit_reorgs_guard ON public.deposit_reorgs;
DROP FUNCTION IF EXISTS ledger_deposit_reorgs_guard();

ALTER TABLE deposit_reorgs
    DROP CONSTRAINT IF EXISTS deposit_reorgs_open_has_no_disposition,
    DROP CONSTRAINT IF EXISTS deposit_reorgs_disposition_check,
    DROP COLUMN IF EXISTS disposition;
