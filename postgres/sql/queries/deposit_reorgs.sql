-- name: BumpOpenDepositReorg :execrows
-- One detection of an anomaly that has an OPEN row for (booking_uid, kind):
-- bump its last_seen_at, strictly -- never to a value <= the current one,
-- even when two detections share a transaction timestamp -- so "still
-- observed" stays distinguishable from "nobody has looked". It does NOT
-- touch the observation state (tx_included / state_version): seeing the same
-- thing again is not new evidence, and ResolveDepositReorg's compare-and-set
-- is on state_version (review-deposit R-1).
--
-- A separate statement from RecordDepositReorg on purpose (R-3 follow-up,
-- migration 038): an UPDATE that meets a row a concurrent resolve has
-- locked waits for it and then re-checks resolved_at on the committed
-- version, so a detection racing a close-out affects zero rows here instead
-- of reading "open" from a snapshot that is already stale. The caller then
-- runs RecordDepositReorg in a fresh snapshot, which sees the close-out.
UPDATE deposit_reorgs
SET last_seen_at = GREATEST(now(), last_seen_at + interval '1 microsecond')
WHERE booking_uid = sqlc.arg(booking_uid)::uuid
  AND kind = sqlc.arg(kind)::text
  AND resolved_at <= 'epoch';

-- name: RecordDepositReorg :execrows
-- The FIRST episode of an anomaly (F5, 2026-12-21 race audit; migrations
-- 035 and 038). Opens a row for (booking_uid, kind) only when there is no
-- earlier episode at all; an open row that appeared since the caller's
-- BumpOpenDepositReorg is bumped instead (ON CONFLICT).
--
-- A detection after a close-out does NOT open a row here: whether it is a
-- new episode depends on whether it contradicts the conclusion the
-- close-out was decided on, and that is ReopenDepositReorg's call, made on
-- the observation (tx_included) rather than on the detection. Before 038
-- this statement reopened on every detection after a close-out unless the
-- credit was fully reversed, so any other close-out (accepted loss, false
-- positive, partial reversal) reopened every recheck tick while the
-- booking stayed inside its window (review-deposit R-3).
--
-- Zero rows affected = there is an earlier, resolved episode and nothing is
-- open. The probe reads the statement's snapshot: a row opened and resolved
-- between that snapshot and the insert would let the insert through as a
-- new episode -- the loud side of a double race, never the silent one.
INSERT INTO deposit_reorgs (uid, kind, booking_uid, chain_id, tx_hash, journal_uid)
SELECT sqlc.arg(uid)::uuid, sqlc.arg(kind)::text, sqlc.arg(booking_uid)::uuid,
       sqlc.arg(chain_id)::bigint, sqlc.arg(tx_hash)::text, sqlc.arg(journal_uid)::text
WHERE NOT EXISTS (SELECT 1 FROM deposit_reorgs r
                  WHERE r.booking_uid = sqlc.arg(booking_uid)::uuid
                    AND r.kind = sqlc.arg(kind)::text
                    AND r.resolved_at > 'epoch')
ON CONFLICT (booking_uid, kind) WHERE resolved_at <= 'epoch' DO UPDATE SET
    last_seen_at = GREATEST(now(), deposit_reorgs.last_seen_at + interval '1 microsecond');

-- name: ReopenDepositReorg :execrows
-- Opens a new episode of an anomaly that was closed out, when an
-- observation CONTRADICTS the conclusion the latest close-out was decided
-- on (migration 038, I-63): the resolved row's tx_included is frozen, so
-- "the tx came back after a close-out decided on 'gone'" and "it left again
-- after one decided on 'back'" are exactly tx_included <> that value. The
-- same conclusion again opens nothing -- the operator already decided on
-- it. The new row copies the anomaly's identity from the resolved one and
-- starts at the observed conclusion, with a fresh state_version.
--
-- Nothing happens with no resolved episode (an anomaly is only ever FIRST
-- opened by a detection, RecordDepositReorg) or with an open one in the
-- statement's snapshot (RecordDepositReorgObservation handles open rows).
-- If an open row appears between the snapshot and the insert, the conflict
-- records the observation on it as a flip, if it is one.
INSERT INTO deposit_reorgs (uid, kind, booking_uid, chain_id, tx_hash, journal_uid, tx_included)
SELECT sqlc.arg(uid)::uuid, latest.kind, latest.booking_uid,
       latest.chain_id, latest.tx_hash, latest.journal_uid, sqlc.arg(tx_included)::boolean
FROM (SELECT r.kind, r.booking_uid, r.chain_id, r.tx_hash, r.journal_uid, r.tx_included
      FROM deposit_reorgs r
      WHERE r.booking_uid = sqlc.arg(booking_uid)::uuid
        AND r.kind = sqlc.arg(kind)::text
        AND r.resolved_at > 'epoch'
      ORDER BY r.id DESC
      LIMIT 1) latest
WHERE latest.tx_included <> sqlc.arg(tx_included)::boolean
  AND NOT EXISTS (SELECT 1 FROM deposit_reorgs o
                  WHERE o.booking_uid = sqlc.arg(booking_uid)::uuid
                    AND o.kind = sqlc.arg(kind)::text
                    AND o.resolved_at <= 'epoch')
ON CONFLICT (booking_uid, kind) WHERE resolved_at <= 'epoch' DO UPDATE SET
    tx_included      = EXCLUDED.tx_included,
    state_version    = nextval('deposit_reorgs_state_version_seq'),
    state_changed_at = now()
WHERE deposit_reorgs.tx_included <> EXCLUDED.tx_included;

-- name: JournalHasReversal :one
-- Whether any reversal journal (reversal_of = this journal) exists -- the
-- check behind a close-out with disposition 'reversed'. Whole or partial
-- (ReverseJournalFraction) both count: the disposition records that the
-- credit was acted on, the note says how much.
SELECT EXISTS (
    SELECT 1 FROM journals r
    JOIN journals j ON r.reversal_of = j.id
    WHERE j.uid = sqlc.arg(journal_uid)::uuid
) AS has_reversal;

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
-- Resolved episodes are history and are never touched (migration 038's
-- guard refuses it); a contradicting observation after a close-out is
-- ReopenDepositReorg's.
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
--
-- The row keeps the tx_included it is closed on -- that is what the version
-- compare guarantees the operator saw -- and migration 038 freezes it:
-- ReopenDepositReorg compares later observations against it. disposition
-- (core.ReorgDisposition) is required by 038's guard and CHECK.
UPDATE deposit_reorgs
SET resolved_at = now(), resolution = sqlc.arg(resolution)::text,
    disposition = sqlc.arg(disposition)::text
WHERE booking_uid = sqlc.arg(booking_uid)::uuid
  AND kind = sqlc.arg(kind)::text
  AND resolved_at <= 'epoch'
  AND state_version = sqlc.arg(seen_state_version)::bigint;
