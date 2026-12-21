-- name: RecordDepositReorg :execrows
-- One detection of an anomaly (F5, 2026-12-21 race audit; migration 033).
--
--   * An OPEN row for (booking_uid, kind) exists: bump its last_seen_at,
--     strictly -- never to a value <= the current one, even when two
--     detections share a transaction timestamp -- because
--     ResolveDepositReorg's compare-and-set reads "last_seen_at moved" as
--     "observed again since the operator looked".
--   * No open row: open a new one. That includes the case where an operator
--     already resolved an earlier episode: the anomaly is observable again,
--     and a resolved row is invisible to HasOpenReorg / ListOpenReorgs, so a
--     bump on it (the old behaviour) dropped the detection on the floor.
--   * Except when the ledger itself shows the earlier episode was handled:
--     the caller passes handled = TRUE (postgres.DepositReorgStore decides
--     it -- for a deep reorg, the credited journal is fully reversed) and
--     there is a resolved episode and no open one. That is the expected end
--     state after on-call follows RUNBOOK §12: the tx stays off chain, the
--     recheck keeps saying so until the booking leaves its window, and
--     reopening on every tick would make resolving impossible.
--
-- Zero rows affected = the handled case, nothing written. The INSERT ...
-- SELECT reads the open/resolved probes in the statement's snapshot; if a
-- resolve commits between that snapshot and the insert, the speculative
-- insert no longer conflicts with the (now resolved) row and a new episode
-- opens -- the loud side of the race, never the silent one.
INSERT INTO deposit_reorgs (uid, kind, booking_uid, chain_id, tx_hash, journal_uid)
SELECT sqlc.arg(uid)::uuid, sqlc.arg(kind)::text, sqlc.arg(booking_uid)::uuid,
       sqlc.arg(chain_id)::bigint, sqlc.arg(tx_hash)::text, sqlc.arg(journal_uid)::text
WHERE NOT (
        sqlc.arg(handled)::boolean
    AND NOT EXISTS (SELECT 1 FROM deposit_reorgs o
                    WHERE o.booking_uid = sqlc.arg(booking_uid)::uuid
                      AND o.kind = sqlc.arg(kind)::text
                      AND o.resolved_at <= 'epoch')
    AND EXISTS (SELECT 1 FROM deposit_reorgs r
                WHERE r.booking_uid = sqlc.arg(booking_uid)::uuid
                  AND r.kind = sqlc.arg(kind)::text
                  AND r.resolved_at > 'epoch')
)
ON CONFLICT (booking_uid, kind) WHERE resolved_at <= 'epoch' DO UPDATE SET
    last_seen_at = GREATEST(now(), deposit_reorgs.last_seen_at + interval '1 microsecond');

-- name: JournalFullyReversed :one
-- Whether reversal journals (reversal_of = this journal) add up to the whole
-- original amount. A partial reversal (ReverseJournalFraction) is NOT fully
-- reversed: the rest of the credit still stands.
SELECT COALESCE((SELECT SUM(r.total_debit) FROM journals r WHERE r.reversal_of = j.id), 0) >= j.total_debit AS fully_reversed
FROM journals j
WHERE j.uid = sqlc.arg(journal_uid)::uuid;

-- name: GetOpenDepositReorg :one
SELECT * FROM deposit_reorgs
WHERE booking_uid = $1 AND kind = $2 AND resolved_at <= 'epoch';

-- name: ListOpenDepositReorgs :many
-- Oldest first: the on-call queue is worked front to back (RUNBOOK §12).
SELECT * FROM deposit_reorgs
WHERE resolved_at <= 'epoch'
ORDER BY id ASC
LIMIT $1;

-- name: ResolveDepositReorg :execrows
-- Closing out is idempotent by being conditional on the row still being
-- open: a second resolve affects zero rows instead of overwriting the first
-- operator's timestamp and note.
--
-- It is also a compare-and-set on last_seen_at (F5): the operator passes the
-- last_seen_at they decided on, and a row the recheck has observed again
-- since then is not closed -- their decision predates the newest evidence.
-- Zero rows; the store tells "nothing open" from "seen since" apart.
UPDATE deposit_reorgs
SET resolved_at = now(), resolution = sqlc.arg(resolution)::text
WHERE booking_uid = sqlc.arg(booking_uid)::uuid
  AND kind = sqlc.arg(kind)::text
  AND resolved_at <= 'epoch'
  AND last_seen_at <= sqlc.arg(seen_last_seen_at)::timestamptz;
