-- name: InsertJournal :one
-- auth_digest/auth_signature/auth_key_id (migration 046, P5) are empty when
-- the caller did not sign this posting. auth_status (migration 051, design
-- doc §7.5) always records WHY: 'signed' / 'unsigned_no_attestor' /
-- 'unsigned_tx_mode' -- see core.AuthStatus.
--
-- ON CONFLICT (idempotency_key) DO NOTHING: a duplicate key returns no row
-- (pgx.ErrNoRows) instead of raising 23505. The caller holds the key's
-- idempotency advisory lock and has already rechecked under it, so a
-- duplicate here means a writer that bypassed the lock committed the key
-- after that recheck. Raising would abort the transaction and make the
-- replay lookup that must follow fail with 25P02; returning no row keeps the
-- transaction usable so postJournalWithQueries can re-read the row and
-- resolve it as a replay (same payload) or ErrConflict (different payload).
INSERT INTO journals (journal_type_id, idempotency_key, total_debit, total_credit, metadata, actor_id, source, reversal_of, event_id, effective_at, uid, auth_digest, auth_signature, auth_key_id, auth_status)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
ON CONFLICT (idempotency_key) DO NOTHING
RETURNING *;

-- name: InsertJournalEntry :one
-- Column order in RETURNING matches the table's physical column order
-- (effective_at was appended after created_at in migration 025) so sqlc
-- matches the generated row to the JournalEntry model instead of minting a
-- distinct one-off row type.
INSERT INTO journal_entries (journal_id, account_holder, currency_id, classification_id, entry_type, amount, effective_at, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, now())
RETURNING id, journal_id, account_holder, currency_id, classification_id, entry_type, amount, created_at, effective_at;

-- name: GetJournal :one
SELECT * FROM journals WHERE id = $1;

-- name: GetJournalForUpdate :one
-- Row-locks the original journal for the duration of the caller's
-- transaction, serializing concurrent ReverseJournalFraction calls against
-- the same journal so their cumulative-reversed-amount checks cannot race.
SELECT * FROM journals WHERE id = $1 FOR UPDATE;

-- name: GetJournalByIdempotencyKey :one
SELECT * FROM journals WHERE idempotency_key = $1;

-- name: ListReversalsByOriginalJournalID :many
-- A journal may now have more than one reversal (partial reversals), so this
-- returns all of them, oldest first. Replaces the old GetReversalByOriginalJournalID
-- :one query, which silently returned an arbitrary single row once multiple
-- reversals became possible.
SELECT * FROM journals WHERE reversal_of = $1 ORDER BY id;

-- name: ListReversalEntriesByOriginal :many
-- All entries across every reversal journal (full or partial) of the given
-- original journal. Used to compute the cumulative amount already reversed
-- per (holder, currency, classification, original entry_type) dimension
-- before allowing another partial reversal.
SELECT je.id, je.journal_id, je.account_holder, je.currency_id, je.classification_id, je.entry_type, je.amount, je.created_at
FROM journal_entries je
JOIN journals j ON j.id = je.journal_id
WHERE j.reversal_of = $1
ORDER BY je.id;

-- name: ListJournalEntries :many
-- Column order matches the table's physical order (see InsertJournalEntry).
-- j.uid rides along so the mapper can emit journal_uid without a per-row lookup.
SELECT je.id, je.journal_id, je.account_holder, je.currency_id, je.classification_id, je.entry_type, je.amount, je.created_at, je.effective_at, j.uid AS journal_uid
FROM journal_entries je
JOIN journals j ON j.id = je.journal_id
WHERE je.journal_id = $1
ORDER BY je.id;

-- name: ListEntriesByAccount :many
-- Column order matches the table's physical order (see InsertJournalEntry).
SELECT je.id, je.journal_id, je.account_holder, je.currency_id, je.classification_id, je.entry_type, je.amount, je.created_at, je.effective_at, j.uid AS journal_uid
FROM journal_entries je
JOIN journals j ON j.id = je.journal_id
-- Keyset pagination, NEWEST FIRST, same direction as ListJournalsCursor
-- (H-m3): an account's entry list is a statement, and the two reads a
-- consumer pages through side by side must not disagree about which end
-- they start from.
WHERE je.account_holder = $1 AND je.currency_id = $2
  AND (sqlc.arg(cursor_id)::bigint = 0 OR je.id < sqlc.arg(cursor_id)::bigint)
ORDER BY je.id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: SumEntriesSinceCheckpoint :many
SELECT
  classification_id,
  entry_type,
  COALESCE(SUM(amount), 0) as total
FROM journal_entries
WHERE account_holder = $1
  AND currency_id = $2
  AND id > sqlc.arg(since_entry_id)::bigint
GROUP BY classification_id, entry_type;

-- name: DistinctClassificationsForAccount :many
SELECT DISTINCT classification_id
FROM journal_entries
WHERE account_holder = $1 AND currency_id = $2
ORDER BY classification_id;

-- name: SumEntriesSinceForClassification :many
SELECT
  entry_type,
  COALESCE(SUM(amount), 0) as total
FROM journal_entries
WHERE account_holder = $1
  AND currency_id = $2
  AND classification_id = $3
  AND id > sqlc.arg(since_entry_id)::bigint
GROUP BY entry_type;

-- name: ListJournalsCursor :many
-- Keyset pagination, NEWEST FIRST (H-m3). cursor_id = 0 means "first page";
-- the caller encodes the last (oldest) row's id as the opaque next_cursor,
-- and the next page is strictly older.
--
-- This used to be `id > cursor ORDER BY id ASC` while docs/openapi.yaml
-- described the endpoint as "descending id" and the holder surface's own
-- journal pagination (holder.sql page_journals) really was DESC: the same
-- API paginated its ledger reads in two directions, and the documented one
-- was the direction nothing implemented.
--
-- Not to be confused with ListRecentJournals (a fixed-size head sample with
-- no cursor, used by verification): conflating "the newest page of a
-- paginated read" with "a sample of the newest rows" is what made the
-- audit's M-1 finding possible.
SELECT * FROM journals
WHERE (sqlc.arg(cursor_id)::bigint = 0 OR id < sqlc.arg(cursor_id)::bigint)
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListRecentJournals :many
-- The NEWEST page_limit journals, newest first -- deliberately a separate
-- query from ListJournalsCursor above, which pages DESCENDING from a cursor
-- (the audit-pagination shape the HTTP list endpoint needs). Until H-m3 that
-- one walked ASCENDING and this comment described it as it was; m-7 of the
-- W3 gate review caught the stale half, which told a reader the opposite of
-- what the query two blocks up now does.
--
-- service.VerifyLedger's step 4 samples "the most recent journals" for a
-- valid P5 signature (design doc §8.4). Before this query existed it called
-- ListJournalsCursor with an empty cursor, i.e. id > 0 ORDER BY id ASC --
-- the OLDEST page, which on any ledger with more than page_limit journals
-- can never contain a freshly forged row (2026-09-02 audit,
-- tamper-evident.md M-1). Sampling has to look where a forgery would land.
--
-- No cursor argument: this is a fixed-size head sample, not a paginated
-- walk. A caller that needs to page through history uses
-- ListJournalsCursor.
SELECT * FROM journals
ORDER BY id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: SumGlobalDebitCredit :many
SELECT
  entry_type,
  COALESCE(SUM(amount), 0) as total
FROM journal_entries
GROUP BY entry_type;

-- name: SumEntriesByAccountClassification :many
-- Reconcile Check#2 comparison basis: each classification's entries are
-- bounded by the watermark of the checkpoint row the CALLER read and is
-- comparing against (classification_ids[i] pairs with last_entry_ids[i]),
-- so checkpoint.balance vs this sum is an exact invariant regardless of
-- in-flight rollups. An unbounded sum would flag every account with
-- unmaterialized entries as "drift" -- permanent false positives on
-- high-frequency system accounts. Classifications the caller has no
-- checkpoint for are not passed and so not summed (their checkpoint balance
-- is implicitly zero over an empty prefix -- nothing to compare).
--
-- The watermark comes in as a parameter, not from a join against
-- balance_checkpoints (2026-12-21 race audit F4). Joined here, it was
-- re-read by a second statement: a rollup that advanced the checkpoint
-- between the caller's checkpoint read and this sum made the sum use the
-- new watermark against the old balance, and a ledger with nothing wrong in
-- it was reported as drifting by exactly the not-yet-rolled-up delta.
-- Bounding by the caller's own row needs no shared snapshot: within a
-- (holder, currency) pair, entry id order is commit order (I-5's
-- load-bearing prerequisite), so every entry at or below a watermark that
-- was ever written to a checkpoint is already committed and visible.
--
-- Two single-argument unnest() calls joined WITH ORDINALITY rather than
-- the multi-argument unnest(a, b): sqlc's catalog does not model the latter
-- (same note as integrity_attestations.sql).
SELECT
  c.classification_id::bigint AS classification_id,
  je.entry_type,
  COALESCE(SUM(je.amount), 0) as total
FROM unnest(sqlc.arg(classification_ids)::bigint[]) WITH ORDINALITY AS c(classification_id, ord)
JOIN unnest(sqlc.arg(last_entry_ids)::bigint[]) WITH ORDINALITY AS w(last_entry_id, ord) ON w.ord = c.ord
JOIN journal_entries je
  ON je.account_holder = sqlc.arg(account_holder)::bigint
 AND je.currency_id = sqlc.arg(currency_id)::bigint
 AND je.classification_id = c.classification_id
 AND je.id <= w.last_entry_id
GROUP BY c.classification_id, je.entry_type;

-- name: VerifyJournalBalanced :one
-- Returns the first currency_id that does not net to zero across the journal's
-- entries, or NULL if the journal is balanced. Run inside the same transaction
-- as the entry inserts, before commit, so a failure rolls back cleanly with a
-- precise "which currency" error. This is the application-layer half of the
-- check; migration 044 restores a DB-layer deferred constraint trigger as the
-- backstop for callers that bypass this query (e.g. direct SQL).
SELECT currency_id
FROM journal_entries
WHERE journal_id = $1
GROUP BY currency_id
HAVING SUM(CASE WHEN entry_type = 'debit' THEN amount ELSE -amount END) <> 0
LIMIT 1;

-- name: AcquireBalanceLock :execrows
-- Take a transaction-scoped advisory lock keyed on (holder, currency_id) so
-- concurrent reserves and journal posts that touch the same pair serialize.
-- The caller passes a stable composite text key (e.g. "balance:<holder>:<currency_id>").
--
-- Single-key form pg_advisory_xact_lock(bigint), hashed through
-- hashtextextended(text, seed) (returns the full 64-bit range) rather than
-- hashtext() (32-bit int4). An earlier revision of this query used the
-- two-key form pg_advisory_xact_lock(1::int4, hashtext(key)) to get
-- namespace separation from AcquireIdempotencyLock below "for free" via
-- PostgreSQL's disjoint two-key lock-tag space -- but that traded the
-- 64-bit hash range for a 32-bit one, and a 32-bit hashtext() collision
-- between two DIFFERENT (holder, currency_id) pairs is reachable at
-- realistic account cardinalities. Because the batch-level defense
-- (sortedUniquePairs in ledger_store.go) only sorts a SINGLE transaction's
-- own pairs by (holder, currency_id) -- not by the hash the lock is
-- actually taken on -- two transactions touching entirely disjoint holder
-- sets whose pairs alias the same 32-bit hash could still interleave into
-- a genuine ABBA, reintroducing the exact deadlock shape this query's
-- namespace separation was meant to close (see M-6, 2026-08-26 independent
-- review; postgres/lock_order_test.go's
-- TestAcquireBalanceLocks_HashCollisionCrossBatchDeadlock_Fixed
-- reproduces a real 40P01 against the 32-bit version using an actual
-- hashtext() collision pair, confirmed by running that test before this
-- fix was applied).
--
-- Namespace separation from AcquireIdempotencyLock is instead carried by a
-- literal string prefix baked into the hashed value itself ('bal:' here,
-- 'idem:' there) rather than by a second int4 lock-tag field. The prefixes
-- differ in their first byte ('b' vs 'i'), so the set of strings this
-- query can hash and the set AcquireIdempotencyLock can hash are disjoint
-- by construction -- no caller-supplied key (idempotency_key has no
-- format restriction; server/handler_journals.go accepts it as-is) can
-- pick a value that lands the two namespaces on the same lock, closing
-- the same ABBA finding concurrency.md originally raised without
-- narrowing the hash width that reopened it.
--
-- Residual, accepted risk noted while fixing M-6 (not itself part of that
-- finding): the two-key form was ALSO disjoint from every single-key
-- pg_advisory_lock/pg_try_advisory_lock caller elsewhere in the codebase
-- (service.advisoryLockKey, an FNV-64a hash of a small fixed set of job
-- names, used by LockedJob and SnapshotService; postgres/migrate.go's
-- clusterMigrationLockKey) via the same lock-tag classid mechanism -- this
-- single-key form shares that 64-bit space with them. A job-name hash
-- landing on the same value as a live (holder,currency) or idempotency key
-- is not attacker-influenceable (job names are fixed constants, not caller
-- input), so the worst case is one skipped or delayed lock-wait, never an
-- incorrect result. Judged negligible; flagged here rather than silently
-- assumed away, and left unmitigated because closing it would mean
-- reserving a bit-pattern across both journals.sql and
-- service/locked_job.go / service/snapshot.go, outside this fix's file
-- scope.
--
-- Why a collision cannot deadlock (corrected 2026-09-02, concurrency.md
-- B-m3): the reason is NOT "every one of those other callers uses the
-- non-blocking pg_try_advisory_lock", which is how this note used to read.
-- The load-bearing property is that PostgreSQL scopes advisory locks to the
-- DATABASE of the connection holding them -- the same property I-47's entire
-- design rests on. postgres/migrate.go's acquireClusterLock deliberately
-- connects to the CLUSTER's `postgres` maintenance database, so its key and
-- the bal: / idem: / job: keys taken on the application database are not in
-- the same lock space at all, whatever their 64-bit values.
--
-- The try-variant claim happens to be true again as of 2026-09-02 (B-m4
-- changed acquireClusterLock from a blocking session-level
-- pg_advisory_lock to a polled pg_try_advisory_lock, and
-- postgres.TestNoBlockingSessionAdvisoryLocks now keeps it that way), but it
-- was false when it was written, and it is the weaker argument: it holds
-- only for as long as nobody adds a blocking session lock. Database scoping
-- holds regardless.
--
-- Boundary, so the next reader knows where the argument stops: if someone
-- installs the ledger schema INTO the cluster's `postgres` maintenance
-- database (nothing prevents it), the migration key and these keys do share
-- one 64-bit space, and this reasoning has to be redone.
-- A transaction-wide snapshot may predate a competing commit, even after
-- we acquire its lock. Only statement snapshots can refresh on the next
-- balance read. PostgreSQL implements READ UNCOMMITTED as READ COMMITTED.
SELECT pg_advisory_xact_lock(hashtextextended('bal:' || sqlc.arg(key)::text, 0))
WHERE current_setting('transaction_isolation') IN ('read committed', 'read uncommitted');

-- name: AcquireIdempotencyLock :exec
-- Serialize concurrent requests that present the same idempotency key, even if
-- they touch different account dimensions. See AcquireBalanceLock's comment
-- above for why the 'idem:' prefix keeps this namespace disjoint from the
-- balance-lock namespace regardless of the key string a caller supplies,
-- and why this is a single-key hashtextextended(text, 0) call (full 64-bit
-- range) rather than the narrower two-key hashtext() form. Collisions
-- within this namespace only reduce concurrency; they do not affect
-- correctness.
SELECT pg_advisory_xact_lock(hashtextextended('idem:' || sqlc.arg(key)::text, 0));

-- name: GetJournalByUID :one
SELECT * FROM journals WHERE uid = $1;

-- name: GetJournalForUpdateByUID :one
SELECT * FROM journals WHERE uid = $1 FOR UPDATE;

-- name: GetJournalUIDByID :one
SELECT uid FROM journals WHERE id = $1;
