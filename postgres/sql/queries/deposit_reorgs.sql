-- name: RecordDepositReorg :execrows
-- One detection of an anomaly (F5, 2026-12-21 race audit; migration 033).
--
--   * An OPEN row for (booking_uid, kind) exists: bump its last_seen_at,
--     strictly -- never to a value <= the current one, even when two
--     detections share a transaction timestamp -- so "still observed" stays
--     distinguishable from "nobody has looked". It does NOT touch the row's
--     observation state (tx_included / state_version): seeing the same
--     thing again is not new evidence, and ResolveDepositReorg's
--     compare-and-set is on state_version (review-deposit R-1). Flips are
--     recorded by RecordDepositReorgObservation.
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

-- name: RecordDepositReorgObservation :execrows
-- Records the conclusion of one recheck of an OPEN anomaly: is its
-- transaction on the canonical chain. Only a FLIP writes anything -- it sets
-- tx_included, draws a new state_version and stamps state_changed_at. The
-- same conclusion again affects zero rows, so a recheck tick that saw
-- nothing new cannot invalidate an operator's pending close-out
-- (review-deposit R-1), while one that saw the opposite does (F5).
-- Resolved episodes are history and are never touched.
UPDATE deposit_reorgs
SET tx_included      = sqlc.arg(tx_included)::boolean,
    state_version    = nextval('deposit_reorgs_state_version_seq'),
    state_changed_at = now()
WHERE booking_uid = sqlc.arg(booking_uid)::uuid
  AND kind = sqlc.arg(kind)::text
  AND resolved_at <= 'epoch'
  AND tx_included <> sqlc.arg(tx_included)::boolean;

-- name: ResolveDepositReorg :execrows
-- Closing out is idempotent by being conditional on the row still being
-- open: a second resolve affects zero rows instead of overwriting the first
-- operator's timestamp and note.
--
-- It is also a compare-and-set on the observation state (F5): the operator
-- passes the state_version of the row they decided on, and if the recheck
-- has since recorded the opposite conclusion (on chain <-> off chain) the
-- version moved and the row is not closed -- their decision predates the
-- newest evidence. Equality, not <=: the version names exactly which
-- (episode, conclusion) the decision was about, and versions come from one
-- table-wide sequence, so one copied from an older episode never matches a
-- newer one. Repeated detections of the same conclusion leave the version
-- alone (R-1). Zero rows; the store tells "nothing open" from "state moved"
-- apart.
UPDATE deposit_reorgs
SET resolved_at = now(), resolution = sqlc.arg(resolution)::text
WHERE booking_uid = sqlc.arg(booking_uid)::uuid
  AND kind = sqlc.arg(kind)::text
  AND resolved_at <= 'epoch'
  AND state_version = sqlc.arg(seen_state_version)::bigint;
