# Breaking changes

This file is part of the release process, not a retrospective. Every change
that can break a consumer at build time or at run time gets an entry here, in
the same commit as the change.

Three kinds of break are in scope:

1. **Go exported surface** — a removed or re-signed symbol, or a new method on
   an exported interface (Go has no sealed interfaces: a consumer's own
   implementation stops compiling). The surface is snapshotted in
   [`api-surface.txt`](api-surface.txt); `TestAPISurface_MatchesSnapshot` makes
   changing it deliberate, and `TestAPISurface_BreakingChangesAreDocumented`
   fails when a removed or changed symbol is not named in this file.
2. **HTTP wire** — a changed field name, type, nullability, status code or
   ordering. `docs/openapi.yaml` is the machine contract; the gates in
   `server/openapi_*_test.go` hold it against the Go handlers in both
   directions.
3. **Schema / data** — a migration a consumer must run, or historical rows
   whose meaning changes. `deployment.md`'s expand → migrate → contract applies;
   an entry must say what the consumer has to do, not only what changed.

`chains/evm` and `anchors/r2` are separate Go modules with their own version
lines; breaks in those are recorded here too, prefixed with the module path.

> **Format.** One `###` heading per symbol or endpoint, so the gate can find
> the symbol name by substring. Say what a consumer must DO, not just what
> moved.

---

## [Unreleased]

### useEntries and prefetchEntries

Pass a nonzero holder and a currency UID. Queries with incomplete filters
stay disabled. Use the same page size on the server and client for hydration.

---

## [0.8.0] — 2026-12-29

Go module only. The first entry is the reason to upgrade.

### Reservations at REPEATABLE READ: v0.7.0 and earlier can over-reserve

Every release up to v0.7.0 can hold more than the balance when a reservation
runs in a `REPEATABLE READ` transaction, without an error; CHANGELOG 0.8.0
describes it. To see whether a database is exposed through its default, run
this as the role the application connects with:

```sql
SHOW default_transaction_isolation;  -- 'read committed': not exposed this way
SELECT coalesce(r.rolname, '(all roles)') AS role,
       coalesce(d.datname, '(all databases)') AS database, s.setconfig
FROM pg_db_role_setting s
LEFT JOIN pg_roles r ON r.oid = s.setrole
LEFT JOIN pg_database d ON d.oid = s.setdatabase
WHERE array_to_string(s.setconfig, ',') LIKE '%default_transaction_isolation%';
```

The host's connection string or pool configuration can set it too, and host
code can pass `pgx.RepeatableRead` to `Service.RunInTxWithOptions`: search for
both.

If it was exposed, look for accounts that are over-reserved now: for each
holder and currency with an open reservation, compare
`Reserver().HeldAmount` with the balance of the classifications whose
`BalanceRole` is available. The upgrade does not change existing
reservations: release the ones that should not stand.

What the upgrade changes for host code is in the two `Service.RunInTx` entries
below.

### Migrations 033-037: locks, and running next to v0.7.0

| Migration | Lock | How long |
|---|---|---|
| `033_period_close_commit_order` | `period_closes`, ACCESS EXCLUSIVE | moments; it refuses if the active close line would change (below) |
| `034_balance_checkpoint_version` | `balance_checkpoints`, ACCESS EXCLUSIVE: balance reads and rollups wait | one scan of the table (a row per account and classification) |
| `035_deposit_reorgs_reopen` | `deposit_reorgs`, ACCESS EXCLUSIVE | two indexes and an update of every row; the table holds reorg anomalies only |
| `036_entries_classification_account_index` | `journal_entries`, SHARE: postings wait, reads do not | an index over all entries; on a large ledger pre-build it (RUNBOOK §23) |
| `037_partition_bounds_utc` | none on a database built in UTC; otherwise four tables, ACCESS EXCLUSIVE | see its own entry |

During a rolling deploy, or after going back to v0.7.0 without the down
migrations:

- v0.7.0 cannot record a deposit reorg once 035 has run (SQLSTATE 42P10): 035
  replaces the unique index its `ON CONFLICT` names. This concerns hosts that
  call `EnableOnchain`. The recheck of the new release detects the reorg again
  while the booking is inside its window, so keep the overlap short.
- Do not call `RebuildCheckpoint` while v0.7.0 runs (see migration 034 below).

### github.com/shopspring/decimal v1.6.0

Importing this module raises decimal to v1.6.0 in the host. By default it
refuses to parse exponents beyond 10,000. No amount the ledger stores comes
near that; check host code that parses decimals of its own.

### Migration 037 (`037_partition_bounds_utc`): month partitions are UTC

Nothing to change in code. On a database built in UTC it changes two function
settings and locks no table. RUNBOOK §11 has the query that tells which one
yours is.

A database whose `journal_entries` months were built in a non-UTC session time
zone has them detached and re-attached with UTC bounds. `journal_entries`,
`journals`, `currencies` and `classifications` are locked (ACCESS EXCLUSIVE)
while those months are scanned: reads and writes wait, so pick a quiet moment.
Postings do not deadlock with it; a transaction that reads entries first and
writes `journals` later can, rarely (SQLSTATE 40P01, `core.ErrTransient`: retry
it). It retries for about two minutes to get the locks, then fails with
`ledger: migration 037 could not lock` and nothing changed; the database is
marked dirty at 37, and the error's hint says how to go on.

### Go modules and workspace

Update host modules and outer workspaces to Go 1.26.12 or newer. On Go 1.27,
use at least 1.27.5 and rebuild the host executable. The repository's
`go.work` recommends Go 1.27.5. Consumers who import a module directly use
their own toolchain settings.

### PostgreSQL connection strings (pgx v5.11 and later)

Importing this module raises pgx in the host from v5.10 to v5.13. Since v5.11
pgx parses connection strings exactly as libpq does. Most are unaffected.
Before upgrading, check every connection string the host passes to pgx
(`DATABASE_URL`, `MIGRATE_DATABASE_URL`) for these. In a
`postgres://` URL:

- **Unescaped `@` in the user name or password.** The host now starts after the
  first `@`, not the last, so connecting fails. Percent-encode special
  characters in user names and passwords (`@` is `%40`, `/` is `%2F`, a space
  is `%20`); a malformed `%` sequence is now an error.
- **`+` in a parameter value** is a plus sign, no longer a space. Write `%20`.
- **A parameter given twice**: the last one applies, no longer the first. This
  raises no error, so look for a repeated `sslmode` in particular.
- **Several hosts and one port**: `h1,h2:5433` is now `h1:5432` and `h2:5433`.
  It used to be port 5433 for both. Give every host its port.
- **IPv6 addresses** need brackets: `postgres://[::1]/db`.

In a `host=... user=...` string, a backslash now escapes the character after
it (write `\\` for one backslash, for example in Windows certificate paths),
and a value containing a space must be quoted.

The full list is in pgx's own changelog under 5.11.0.

### service.CheckpointReadWriter.UpsertCheckpoint

The signature is now `UpsertCheckpoint(ctx, cp, expectedVersion int64)
(bool, error)`. `expectedVersion` is the `Version` of the checkpoint you read
before computing `cp`, or 0 if you read none. Return `false, nil` without
writing when the stored row no longer has that version. Custom
implementations must give the row a new version on every write, one never
issued before for that row. The postgres adapter
(`postgres.RollupAdapter.UpsertCheckpoint`) gets this from migration 034's
trigger. Callers that write
checkpoints directly pass the version they read and handle `false`; the
rollup worker drops its result in that case. `service.BalanceCheckpoint`
gains a `Version` field.

### service.AccountEntrySummer.SumEntriesByAccountClassification

The method takes one more argument: `watermarks map[int64]int64`, keyed by
classification id. Sum each classification's entries with
`id <= watermarks[classification_id]`. Skip classifications that are not in
the map. Do not read the watermark from `balance_checkpoints` yourself.
`service.ReconciliationService.ReconcileAccount` passes the `last_entry_id`
of each checkpoint row it read, so the row is compared with exactly the
entries it covers. `postgres.RollupAdapter.SumEntriesByAccountClassification`
has the same new signature.

### balance_checkpoints.version (migration 034)

Run migration 034. It adds `balance_checkpoints.version BIGINT NOT NULL
DEFAULT 1`, the sequence `balance_checkpoint_version_seq` (starts at 2) and
the trigger `balance_checkpoints_version`, which stamps every INSERT and
UPDATE on the table with the next value of that sequence. Existing rows keep
version 1. Writers do not set `version` themselves; a value a statement sets
is overwritten. Anything that writes `balance_checkpoints` outside this
library, and the previous release during a rolling deploy, therefore changes
the version without knowing about it, and a rollup worker that read the row
earlier is refused. Do not run `RebuildCheckpoint` until no process of the
previous release is left: the previous release's rollup write has no version
check and can still undo a repair (docs/RUNBOOK.md §22).

### period_closes ordering (migration 033)

The active close line is the period close with the highest `id`, which is
the one that committed last. `created_at` no longer decides it. Run migration
033. It changes `period_closes.created_at` to default to `clock_timestamp()`
and drops `idx_period_closes_created`. Existing rows are not rewritten.

Before deploying, run the read-only query in docs/RUNBOOK.md §22. If the
newest row by `created_at` and the newest row by `id` have different
`close_before` values, the switch would change the active close line, and
migration 033 refuses with `would change the active period-close line`
(nothing applied, version 33 left dirty). Append the line you intend with
`ClosePeriod` on the current release first; RUNBOOK §22 has the steps.

### core.Metrics.RollupWriteDropped

`core.Metrics` gains `RollupWriteDropped()`. The rollup worker calls it when
its checkpoint write is refused because the row changed since it was read
(migration 034's version). Such an item is no longer counted by
`RollupProcessed`, and `RollupWorker.ProcessBatch` no longer includes it in
the count it returns; it is not counted by `RollupItemFailed` either.
Embedding `core.NoopMetrics`: nothing to do. Implementing the interface by
hand: add the method, or switch to embedding.
`observability.PrometheusMetrics.RollupWriteDropped` increments
`ledger_rollup_writes_dropped_total`.

### Service.RunInTxWithOptions

Balance-locking writes now require statement-level snapshots. Hosts using
`Service.RunInTxWithOptions` or a pool default of `REPEATABLE READ` or
`SERIALIZABLE` must select `pgx.ReadCommitted` for these writes. A transaction
snapshot can predate an already committed reservation or account freeze,
even after the lock wait. The ledger returns `core.ErrInvalidInput` before
such a write. Read-only transactions can keep their previous isolation.

### Service.RunInTx, Service.RunInTxWithOptions and every pool-mode store write (isolation no longer inherited)

Run time only; no signature changed. Transactions the library opens itself
now name `READ COMMITTED` instead of inheriting the session's
`default_transaction_isolation`. This covers `RunInTx`, `RunInTxWithOptions`
with an empty `IsoLevel`, and every store method that opens its own
transaction in pool mode: `PostJournal`, `ExecuteTemplate(Batch)`,
`ReverseJournal(Fraction)`, `Reserve`, `Settle`, `SettlePartial`,
`FinalizeSettlement`, `Release`, `Booker.Transition`, period close, account
policy, attestation and the other writers. Snapshot reads that already
requested `REPEATABLE READ` keep it.

What a host must do:

- Nothing, if the server runs the PostgreSQL default (`READ COMMITTED`).
- If a deployment sets `default_transaction_isolation` to `REPEATABLE READ` or
  `SERIALIZABLE` (server, database or role), library writes now succeed where
  they used to return `core.ErrInvalidInput`. The most visible effect is
  `service.ExpirationService`: under that setting it used to log one `Error`
  per reservation and never release an expired hold. It now releases them.
- A host that relied on the session default to run its own writes inside
  `RunInTx` at a stricter level must now ask for that level with
  `RunInTxWithOptions`. Balance-locking writes still refuse it.

### Reserver.Settle, Reserver.SettlePartial, Reserver.FinalizeSettlement and Reserver.Release

Run time only; no signature changed. Before taking the reservation's row lock,
each now takes the idempotency lock on its key, then the balance locks on the
reservation's `(holder, currency)` and `(SystemAccountHolder(holder),
currency)` pairs, and holds them to commit (I-4, I-49). What a host must do:

- Run them in a `READ COMMITTED` transaction, like every other balance-locking
  write (see `Service.RunInTxWithOptions` above). Under `REPEATABLE READ` or
  `SERIALIZABLE` they now return `core.ErrInvalidInput`.
- In a composed transaction that already holds balance locks on other pairs
  before it calls one of these, take the whole set first with
  `LockForTemplates` (`Capture` and `Exchange` already do). Otherwise the
  transaction can deadlock with a concurrent deposit; PostgreSQL resolves that
  as `core.ErrTransient`, so replay it with unchanged keys.
- In a composed transaction, call `Booker.Transition`, `ReverseJournal` and
  `ReverseJournalFraction` **before** these methods, not after. They take a
  booking row or an original-journal row lock, and other paths take those rows
  before the balance locks: `Transition` followed by `PostJournal` with
  `EventUID` (the Event-Journal recipe, and every redelivered deposit webhook),
  and a pool-mode reversal of the same journal. Before this change a
  transaction such as `RunInTx{ Settle; Transition(B) }` held only the
  reservation row when it reached `Transition` and never deadlocked. It now
  holds the balance locks, and a concurrent `RunInTx{ Transition(B);
  PostJournal(EventUID) }` on the same booking deadlocks with it
  (`TestReserver_SettleThenTransition_DeadlocksWithEventLinkedDeposit`; the
  same shape with `ReverseJournal` is
  `TestReserver_ReleaseThenReverseJournal_DeadlocksWithConcurrentReversal`).
  Reordering to `RunInTx{ Transition(B); Settle; charge }` removes the cycle
  (`TestReserver_TransitionThenSettle_NoDeadlockWithEventLinkedDeposit`).
- A journal posted after one of these methods takes its idempotency lock after
  the balance locks. It can only cycle with another transaction that holds the
  same key and is waiting for these pairs, which means a key reused by an
  unrelated operation. Give every journal its own key. A replay of the same
  composed transaction does not cycle, because it blocks on the first
  idempotency lock before it holds anything.
- If a transaction breaks either rule, PostgreSQL detects the deadlock and
  aborts one side, and the ledger returns `core.ErrTransient` (`core.IsRetryable`
  is true). Nothing from the aborted side is committed. Roll back and rerun the
  whole `RunInTx` callback with the same idempotency keys; rerunning only the
  failed call inside the aborted transaction is not possible.
  `ledger.RetryIdempotent` fits single-key operations; for a composed
  transaction, derive every key from the operation's business identifier
  outside the retry loop.
- A gated `Reserve` (`RequireVerifiedBalance`) for the same holder and currency
  now waits for an open settling transaction to commit or roll back. A
  long-running `RunInTx` callback around `Settle` delays withdrawals by the
  same amount.

`RunInTx{ Settle; charge }` on the reservation's own pairs, as
`examples/billing` composes it, is safe against concurrent deposits, Reserve
and other discharges. Its charge's idempotency lock comes after the balance
locks, so the key rule above applies.

### LedgerStore.PostJournal and ReserverStore.Reserve (duplicate key after the locked recheck)

The `InsertJournal` and `InsertReservation` queries now use `ON CONFLICT
(idempotency_key) DO NOTHING`. A writer that bypasses the idempotency lock can
still commit the same key after the store's locked recheck. The store then
re-reads the row and resolves the call: the same payload returns the original
record, and a different payload returns `core.ErrConflict`. Before this
change, these calls failed with `25P02`, the error PostgreSQL returns after a
transaction has aborted. Callers that matched that error's text must match
`core.ErrConflict` instead.

### GetSnapshotBalance and GetBalanceTrends

Use the UTC business date. Point-in-time reads include unchanged positions
on days when sparse storage skipped their rows. Range queries for stored
snapshots still return just the dates and classifications the worker wrote.
Journal activity corrects stale values on those dates. Use the balance
breakdown for spending decisions.

### POST /reservations and POST /holder-tokens

Send whole seconds. Omit the duration or send zero to use the default.
Negative or overflowing durations return HTTP 400. An explicit token
lifetime must fit the configured maximum.

### HTTP idempotency keys

Send one `Idempotency-Key` header or one `idempotency_key` in the body.
If both are present, use identical values. Conflicting nonempty values,
including case variants of the field name, return HTTP 400.

### `postgres.DepositReorgStore.ResolveReorg` takes the `state_version` it was decided on; `ledger-cli reorgs resolve` needs `--state-version`; `service.ReorgRecorder` gains `RecordReorgObservation`

`ResolveReorg(ctx, kind, bookingUID, resolution, seenStateVersion int64)`.
Pass the `StateVersion` of the row you decided on, as returned by
`ListOpenReorgs`. It changes only when the recheck records the opposite
conclusion about the transaction (on chain <-> off chain); repeated
detections of the same conclusion leave it alone, so a close-out goes
through unless what it was decided on has flipped. If it has, the call
returns `core.ErrConflict` and the row stays open: re-list and decide again.
The comparison is exact, and versions are unique across all rows, so a
version copied from an older episode never closes a newer one. A
non-positive version is `core.ErrInvalidInput`. Nothing open is still
`core.ErrNotFound`. On the CLI, add `--state-version <N>` copied from
`reorgs list`.

`core.DepositReorg` gains `TxIncluded`, `StateVersion` and `StateChangedAt`
(JSON `tx_included`, `state_version`, `state_changed_at`).

`service.ReorgRecorder` gains
`RecordReorgObservation(ctx, kind, bookingUID string, txIncluded bool) error`,
called by the recheck on every observation of an open anomaly; only a flip of
the conclusion is written. `postgres.DepositReorgStore` implements it. A
custom `ReorgRecorder` must add it: without flips recorded, a close-out
decided on "tx back on chain" cannot be refused when the tx leaves again.

Behaviour, with migration 035 (`035_deposit_reorgs_reopen`, run it with the
release): a detection after a close-out now opens a **new** `deposit_reorgs`
row for the same `(booking_uid, kind)` instead of bumping the closed one. The
only exception is a deep reorg whose journal is fully reversed. One booking
can therefore have several rows, at most one of them open. Code that read
`(booking_uid, kind)` as a unique key over all rows must filter on
`resolved_at <= 'epoch'` or pick the newest row. `RecordReorg` advances
`last_seen_at` strictly on every detection; that column is no longer what a
close-out is compared against. Migration 035 also adds `tx_included`,
`state_version` (own sequence) and `state_changed_at`. Migration 035's down script fails
once any `(booking, kind)` has two rows; it does not delete close-out
history. See I-63.

### `postgres.PendingStore.ExpirePendingOlderThan`: releases only stale pending money, new key format

The sweeper now releases, per `(holder, currency)`, the pending balance minus
what journals created within the threshold added to it. Before, it released
the oldest `deposit_pending` journal's amount (capped at the balance), and
that could be a fresh deposit's money. The returned count is releases this
call **posted**; replays are no longer counted. Expiry journals are keyed
`pending:expire:holder=<h>:currency=<uid>:through_entry=<id>`, not
`pending:expire:journal=<id>`. Both forms are inside the reserved
`pending:expire:` prefix. Anything that parsed the old key to find "the
expired deposit" must stop: a release is not tied to one deposit. See I-72.

### `core.Metrics` gains `PendingExpiryBlocked(count int64)`; migration 036

A `core.Metrics` implementation that does not embed `core.NoopMetrics` must
add `PendingExpiryBlocked(count int64)`. It is a gauge sampled on every
`ExpirePendingOlderThan` call: pending dimensions holding money older than
the threshold that the sweeper cannot release (I-72's liveness limit).
`observability.PrometheusMetrics` exports it as
`ledger_pending_expiry_blocked`. Alert on it staying above zero for longer
than the sweep threshold; RUNBOOK §23 is the procedure.

`postgres.PendingStore` gains `WithMetrics` and `ListPendingExpiryBlocked`
(also `ledger-cli pending blocked`); `ledger.New` wires the metrics. The
sweeper now takes its cutoff from the database clock instead of the process
clock, and retries a dimension that moved under it up to three times in the
same call.

Migration 036 (`036_entries_classification_account_index`) adds
`idx_entries_classification_account` on `journal_entries`. Applied by the
migration it blocks journal posting while each partition's index builds; on
a large deployment pre-build it as RUNBOOK §23 shows.

### Generated PostgreSQL queries: pending expiry and deposit reorgs

`sqlcgen.Queries.ListPendingJournalsOlderThan` (with
`ListPendingJournalsOlderThanParams` / `ListPendingJournalsOlderThanRow`) is
replaced by `ListPendingExpiryCandidates` and `GetPendingExpiryState`.
`sqlcgen.Queries.RecordDepositReorg` returns `(int64, error)`; its params gain
`Handled`. `sqlcgen.ResolveDepositReorgParams` gains `SeenStateVersion`.
`sqlcgen.DepositReorg` gains `TxIncluded`, `StateVersion`, `StateChangedAt`.
New: `JournalFullyReversed`, `RecordDepositReorgObservation`,
`ListPendingExpiryBlocked`, `PendingExpiryCutoff`.
`ListPendingExpiryCandidates` was rewritten (same parameters and row). Use the `postgres` store methods instead.

### Generated PostgreSQL queries

Applications using the supported Go facade need no generated-code changes.
Direct users of `sqlcgen.Queries.AcquireBalanceLock` must check the affected
row count. The internal queries `GetBalanceTrendGapFill`,
`GetBalanceAtForTrendDimension`, `ListBalanceTrendSnapshotStaleness`,
`GetMaxEntryCreatedAtForDimensionBefore`, `GetMaxEntryCreatedAtForHolderCurrencyBefore`,
`GetSnapshotBalances`, `ListBalancesAtForHolderCurrency` and
`ListSnapshotsByDateRange` have been consolidated into `ListBalanceHistory`.
Use the public snapshot and trend readers to obtain balances.

### service.Worker setters: SetEventDeliverer, SetFullReconciler, SetPartitionService, SetAttestor, SetPool, SetAuthVerifier, SetRuntimeRoleWarning, SetLocalPoller, AllowSilent

Each of these now returns `error`. Configure the Worker before `Run` and
check the result: once `Run` has started, every one of them changes nothing
and returns an error wrapping `core.ErrInvalidInput`. Run reads the
configuration once, at startup, and the job loops never re-read it, so a
late call used to race the running jobs (and `SetEventDeliverer(nil)` turned
every later tick into a recovered panic). `SetAttestor` can still override
the anchorless default that `ledger.Service.Worker` wires, between
`Worker()` and `Run`; it can no longer swap the anchor on a running Worker.
Callers that ignored the setters' (formerly absent) result still compile;
`errcheck` will flag them.

### service.Worker.Subscribe

Every `Subscribe` after `Run` now returns an error wrapping
`core.ErrInvalidInput`, not only the first. Register all in-process handlers
before starting the Worker. A second `Subscribe` on a running Worker used to
succeed and race the event_callback loop.

### ledger.Service.EnableOnchain

A second call — including one racing the first — fails with an error
wrapping `core.ErrConflict` and returns no instance. Exactly one call ever
succeeds, and `Onchain()` and every `RunInTx` clone return that one
instance. The second call already failed before; only the wrapped sentinel
is new, so `errors.Is(err, core.ErrConflict)` now identifies it.

### server.Server optional dependencies

`SetDepositAddressProvider`, `SetDepositIngester`, `SetDeadLetterService`,
`SetDepositReviewer`, `SetWebhookNonceRecorder`, `SetMetricsHandler` and
`SetHolderSurface` keep their signatures and are now safe to call while the
Server is serving. Still wire them before serving:
`SetWebhookNonceRecorder` in particular leaves replay protection off for
every callback that arrives before it is installed.

## [0.7.0] — 2026-11-26

### All HTTP write routes: reserved `idempotency_key` prefixes

Every HTTP write route (`POST` / `PUT` / `PATCH` / `DELETE`; webhook callbacks
excepted) now refuses a caller-supplied idempotency key starting with
`deposit-`, `sweep-`, `webhook-`, `expire-`, `pending:expire:` or `reversal:`
with `400` / `10001` (field `idempotency_key`), whether it arrives in the
`Idempotency-Key` header or as the top-level `idempotency_key` body member
(the body is read the way the handlers read it: the first JSON value, trailing
bytes ignored). Those prefixes are the namespaces the ledger derives its own
keys in (`core.IsSystemIdempotencyKey`, new `core.IdempotencyPrefixExpire`,
`core.IdempotencyPrefixPendingExpire`, `core.IdempotencyPrefixReversal`);
keys are table-wide unique, so a caller-held key there -- a booking under the
sweep saga's next `sweep-<chain>-<token>-<nonce>`, a transition of the
caller's own booking under `deposit-confirmed-<victim uid>`, a journal under
`deposit-confirm-<victim uid>`, `expire-booking-<uid>`,
`pending:expire:journal=<id>`, `reversal:<journal uid>:<reason>` -- made the
system's own write fail with `ErrConflict` for good (for `reversal:`, a reorg
auto-reversal was skipped silently). `POST /journals/{uid}/reverse` is
unaffected: it already took no caller key; a `reverse-partial` caller whose
own key started with `reversal:` must pick another. A client using one of these
prefixes for its own keys must pick another (`deposit:` and similar are
fine; note `ledger.NewIdempotencyKey("deposit-confirm")` yields
`deposit-confirm:<hex>`, which is refused over HTTP). The RUNBOOK §15 manual
recovery key is now `recover-sweep-<uid>-<tx hash>`. Library calls
(`Booker`, `JournalWriter`, ...) are unchanged.

### `POST /api/v1/bookings` / `.../transition`, `Booker.CreateBooking` / `Transition`: deposit-identity metadata is normalized; invalid values are refused

Booking metadata that carries all three of `chain_id`, `tx_hash` and
`txlog_seq` (the on-chain deposit identity, I-71) is stored in one spelling
(`core.NormalizeDepositIdentityMetadata`): a `0x`/`0X`-prefixed `tx_hash`
is lowercased, and a `chain_id` / `txlog_seq` that parses as a base-10
integer is rewritten as `strconv.FormatInt` prints it (`01`, `+1` -> `1`).
The stored metadata, the returned booking and the idempotency comparison all
see the normalized values, so a retry in the original spelling resolves to
the original booking, and a different-key booking naming the same log in
another spelling is `409` / `ErrConflict` from the unique index. Only values
that are not an identity are refused with `400` / `ErrInvalidInput`: a
`tx_hash` without the `0x`/`0X` prefix (base58, bare hex), a
non-numeric `chain_id` such as `solana-mainnet`, a padded ` 1`. This runs on
create and on the merged metadata of every transition, over HTTP and in the
library. Callers storing non-EVM identifiers under those three keys must
rename their keys (any key set that is not all three is untouched). A
consumer that reads metadata back sees the normalized spelling, not what it
sent. Existing non-canonical rows are normalized by their next transition,
which can collide with a canonical row for the same log; RUNBOOK §13 "Before
deploying" lists them. (`core.ValidateDepositIdentityMetadata`, which
refused instead, never shipped in a release and is replaced by
`core.NormalizeDepositIdentityMetadata`.)

### `getBalances` / `useBalances` / `prefetchBalances`: currency is required

The existing Go endpoint requires `currency_uid`; the SDK previously omitted
it and real requests failed with HTTP 400. Pass the currency UID as the second
argument to `client.getBalances` and `useBalances`, or the fourth argument to
`prefetchBalances(queryClient, client, holder, currencyUid)`. Pass it as the third
argument to `ledgerKeys.balances(scope, holder, currencyUid)` as well. The list
key ends in `[holder, currencyUid, "classifications"]`, so it cannot collide with
the existing aggregate-by-currency object key.

**What a consumer must do.** Supply one explicitly selected currency and update
any direct cache seeding. These balances are booked quantities, not balances
after reservation holds. No HTTP contract or core accounting behavior changed.
`getJournal` keeps its public `{ journal, entries }` result and now adapts the
actual flat wire response correctly.

### Bundled dashboard mutations require an exact same-origin `Origin`

The dashboard BFF and login/logout routes reject absent, opaque, malformed and
cross-origin `Origin` headers on non-GET/HEAD requests, including a different
port on the same host. The session cookie alone does not authorize that origin.

**What a consumer must do.** Browser requests from the dashboard work unchanged.
For scripted dashboard requests, send its exact origin. Behind a reverse proxy,
set the server-only `DASHBOARD_PUBLIC_ORIGIN` to the canonical public HTTP(S)
origin (scheme, hostname and optional port, no path/query/credentials). Otherwise
the request Host authority plus framework URL scheme supply the origin;
missing/malformed Host is rejected. This preserves loopback host aliases that
Next.js normalizes in its URL. The check does not read forwarding headers;
proxies that rewrite Host or terminate TLS should configure the public origin.
This applies to the bundled host, not the standalone Go API or SDK host
applications.

### `ledgerKeys` / `LedgerClientConfig.cacheScope`: scope-first cache keys

All admin query keys and invalidation prefixes now require the resolved client
scope, for example `ledgerKeys.balances(client.cacheScope, holder, currencyUid)` and
`ledgerKeys.all(client.cacheScope)`. Old unscoped factory calls no longer compile.
The optional public input is `cacheScope: { backend: string; identity: string }`;
`client.cacheScope` is the resolved `LedgerQueryScope`, not that input object.

**What a consumer must do.** Update direct cache reads/seeding/invalidation and
share the same non-secret logical scope between SSR and browser clients.
Default scopes are isolated per client and cannot hydrate a different client.
Change explicit identity on login/logout, tenant/account switches and permission
changes, including hidden BFF cookie changes. Different URLs may name the same
backend; identical URLs may serve different identities. Never use a token,
cookie, API key or private URL as a scope. A new API key does not override an
unchanged explicit identity. Retained host QueryClients can retain old entries;
scope isolation does not promise to erase them. See the
[frontend guide](frontend.md#server-prefetch-rsc).

### `LEDGER_CACHE_BACKEND_ID`: required for the bundled production dashboard

The `web/` host resolves a public logical backend ID at request time. Production
must set `LEDGER_CACHE_BACKEND_ID`; development defaults to `local-ledger`.
Change it when changing the actual backend. Root layout cookie access makes
pages dynamic, and login/logout `router.refresh()` updates the provider scope.
Builds do not require deployment credentials or this setting.

**What a consumer must do.** Add this non-secret value to production runtime
configuration. It is a host setting, not an environment variable read by the
framework-independent React package. Keep API/auth secrets server-side.

### `LedgerClient.createBooking` / `transitionBooking`: generated input bodies

Mutation JSON inputs now derive from the generated OpenAPI operation bodies.
Booking metadata is `Record<string, string>`, matching the Go input; nested
objects and arbitrary values were never valid server booking metadata.
The exported legacy `CreateBookingBody` / `TransitionBookingBody` types remain
available but are no longer the source of these client parameter types.

**What a consumer must do.** Type new inputs with
`Parameters<LedgerClient["createBooking"]>[0]` and
`Parameters<LedgerClient["transitionBooking"]>[1]`, and explicitly choose string
metadata labels. Transition's third `idempotencyKey` argument remains required;
its header carries the key omitted from the second argument. Retain the same key
on delivery retry. Other generated inputs now accept their actual optional wire
fields, including journal event/actor/effective time, template metadata,
classification lifecycle, journal-type holder kind and transition source.
This change does not add a general runtime DTO validator or new endpoints.

### `LedgerClient.previewTemplate`: custom amounts belong in `amounts`

Use `{ holder_id, currency_uid, amounts: { gross: "100", fee: "2.5" } }`.
The single-string shorthand `{ holder_id, currency_uid, amount: "100" }` remains
and is serialized as `amounts: { amount: "100" }`. Arbitrary flattened amount
keys and numeric amounts are not supported inputs. Supplying both `amount` and
`amounts`, or neither, rejects the Promise with `TypeError` before fetch, even
when both forms would contain the same value. TypeScript's union alone does not
exclude every mixed structural assignment; handle the asynchronous failure.

**What a consumer must do.** Move custom fields into `amounts`, keep decimal
strings, and select exactly one input form. No server wire contract changed.

### `Service.Capture` / `examples/credits-topup`: additive facade, explicit demo boundary

`CaptureInput`, `CaptureResult`, `Service.Capture` and the separate
`core.ReservationReader` are additive Go APIs. Existing `Reserver` and
`QueryProvider` implementations gain no required methods. There is no new
Capture HTTP route or SDK method. Capture accepts only available user entries;
memo-bearing fee templates require explicit host composition.

The credits demo's v3 namespace is for a **fresh dedicated demo database**.
Its prior `:settle` / `:charge` suffixes remain, but Capture adds reserved
`capture_mode` and `capture_template_code` metadata alongside `reservation_uid`.
Those payloads differ from old submitted events.

**What a consumer must do.** Do not re-key, rewrite or automatically replay old
events through Capture to bypass conflicts. Preserve their original handler or
use an explicit reconciliation/migration policy. The demo rejects legacy demo
journals/reservations before configuration/accounting writes; schema bootstrap
can still run first. Same v3 event IDs/payloads replay normally. Changing
full/partial mode may return `ErrInvalidTransition` before the journal conflict
check. Propagate transaction errors; this facade has no nested savepoint.
Unsigned transaction journals and the verified-hold restrictions are documented
in [Recipe 4](COOKBOOK.md#recipe-4--spending-credits-reserve--capture).

### `@azex/ledger-react` / `createLedgerClient`: holder IDs must be safe integers

The numeric admin SDK now rejects holder IDs outside JavaScript's safe integer
range (`-9007199254740991` through `9007199254740991`), as well as fractional
and non-finite values. Requests are checked before fetch across holder path,
query and body fields, including batch holders and journal entries. Successful
responses are checked before returning holder-bearing rows, nested entries,
balances and reconciliation details; one unsafe holder rejects the entire
response. `createServerLedgerClient` delegates to the same boundary.

The error is a `RangeError` with `name: "UnsafeHolderError"`,
`code: "LEDGER_UNSAFE_HOLDER"` and a `location` such as
`request.body.holder_ids[1]` or `response.list[1].account_holder`. A response
error does not undo a server-side mutation; retain the original idempotency
key when reconciling or retrying that operation.

**What a consumer must do.** Keep SDK holder IDs within that exact range and
handle the error instead of continuing with a rounded ID. Both
`9007199254740992` and `9007199254740993` are rejected even though ordinary
JavaScript decoding collapses them to the same number. Never truncate, hash,
take a modulus or call `Number`/`parseInt` on a large external identifier to
make it fit. New host integrations may maintain an authoritative mapping from
external string IDs to stable safe ledger holder IDs. Existing large int64
ledger holders need a host backend that preserves int64 (for example the Go
library), or a separately versioned string-wire integration; do not silently
remap existing accounts.

The Go int64 and HTTP numeric wire contracts are unchanged. This SDK does not
claim full int64 support. Negative system holders and zero sentinels remain
subject to each endpoint's existing server-side rules. Metadata, template
amount maps and actor IDs are not holder fields and are not checked by this
boundary. UI text parsing is a separate integration concern.

### `GET /holder/transactions` / `core.HolderTransaction.QuotesOmitted`: quotes only on a single-holder journal

**Landed (2026-10-10 fix wave 2, second opinion Major 2).** A statement row's
`quotes` used to be the journal's whole `conversion_quotes` metadata, while
the row itself is filtered to one holder -- so on a journal with user-side
entries for several holders (a batch charge) each holder saw every holder's
usage, rates and amounts. `quotes` is now returned only when every user-side
entry of the journal belongs to the requesting holder; otherwise it is `[]`
and the new field `quotes_omitted` (`core.HolderTransaction.QuotesOmitted`,
always on the wire, `false` by default) is `true`. Such a journal's quotes are
not decoded at all, so a corrupt quote on a shared journal no longer fails the
page with `core.ErrCorruptData`. `@azex/ledger-react`'s `WalletTransaction`
gains a required `quotes_omitted: boolean`, both skins render it through the
new `quotesOmittedLabel` prop (default "Breakdown unavailable"), and the
headless entry exports `describeQuoteLine` and `DEFAULT_QUOTES_OMITTED_LABEL`.

**What a consumer must do.** A host that posts one journal for several users
and wants each to see their own breakdown must post one journal per holder.
A client that rendered "no quotes" as "no conversion" should check
`quotes_omitted`. TypeScript code that constructs a `WalletTransaction`
literal (test fixtures, mocks) must add `quotes_omitted`.

### `ledger.ExchangeInput.FundingUID` / `SellTemplateCode` / `BuyTemplateCode`: checked, not trusted

**Landed (2026-10-10 fix wave 2, second opinion Major 1 + security review m-5).**
`Exchange` now verifies, inside its transaction, what the two rendered FX
journals did. The strengthened available-balance contract requires the sell
journal's available net to equal `-Quantity` and the buy journal's available net
to equal `+Quote.TargetAmount`, signed by each classification's normal side.
Every other user classification must independently have zero net change;
pending/locked/memo cannot offset one another or an incorrect available amount.
Each leg is restricted to its currency and the holder/system-counterpart pair.
A template
override that does anything else -- e.g. `"fx_buy"` on both legs, which used to
credit the holder twice -- is `core.ErrInvalidInput` and everything rolls back.
`FundingUID` must be the uid of a journal with an entry for `HolderID` in the
source currency; a uid that does not exist, belongs to another holder or is in
another currency is `core.ErrInvalidInput`, refused before any write.

**What a consumer must do.** Pass the deposit *journal* uid as `FundingUID` --
for a booking-modelled deposit, the confirmed booking's `JournalUID`, not the
booking uid (`docs/COOKBOOK.md` used to show the booking uid). Custom
templates must satisfy the available and non-available rules above; former
role-bearing-total overrides may now be refused, including on replay. Do not
change an already committed event's key or rewrite its entries to evade this
check; retain a compatible historical handler or reconcile explicitly. A retry of an exchange
that originally committed with a funding reference the new check refuses
fails with `core.ErrInvalidInput` instead of replaying.

### `core.ConversionQuote.Validate`: `target_amount` must follow from the quote's own rate

**Landed (2026-10-10 fix wave 2, security review m-5).** `Validate` -- and so
`EncodeConversionQuotes`, `DecodeConversionQuotes` and every journal write
carrying `metadata["conversion_quotes"]` (`JournalInput.Validate`) -- now
recomputes the conversion through `core.FixedRate.Convert` on the quote's own
fields and requires `target_amount` to equal `source_quantity x rate` rounded
with `rounding` at `target_exponent`, and `source_quantity` to fit
`source_exponent`. A quote that breaks either (`1 x 1000 -> 999999`, an amount
carrying more places than `target_exponent`, a rounding mode that did not
produce the amount) is `core.ErrInvalidInput` (`400` / `10001`); a quantity
finer than `source_exponent` also keeps `core.ErrPrecisionExceeded` in the
chain. Before, `Validate` did not recompute, so the holder statement could
explain a charge with numbers that do not follow from its rate.

**What a consumer must do.** Nothing, if every quote comes from
`core.FixedRate.Quote` (as `Exchange` and `examples/credits-topup` do): those
are consistent by construction. A host that builds `ConversionQuote` values
by hand -- or prices a line by summing sub-amounts under one quote -- must make
each quote's `target_amount` the rounded product of its own quantity and rate,
or write one quote per priced line. Stored journals are not re-validated on
write, but the holder statement decodes with the same rule: a pre-existing
row whose quote does not satisfy it fails `GET /holder/transactions` with
`core.ErrCorruptData` (`500` / `19001`), as any undecodable quote does.

### `core.CurrencyInput.Validate` / `POST /currencies`: currency-code charset

**Landed (2026-10-09 security review m-2).** A currency code is now 1-64
characters from `[A-Za-z0-9_.-]`. It used to be "non-empty", so a code with
whitespace, control characters or Unicode format characters (a
right-to-left override U+202E, a zero-width joiner U+200D) was accepted and
then rendered verbatim on holder statements and conversion quotes, where it
can reverse or disguise what the line says. The same rule now applies to
`core.FixedRate.Validate` (hence `Convert` / `Quote` / `Exchange`) and
`core.ConversionQuote.Validate`'s `SourceCode` / `TargetCode`, and both now
also require `Version` to be valid UTF-8 without control characters (encoding/json turns every invalid
byte into U+FFFD, so two different invalid versions encoded to one payload and
a changed-version retry replayed instead of raising `core.ErrConflict`), so
`EncodeConversionQuotes`, `DecodeConversionQuotes` and every journal write
carrying `metadata["conversion_quotes"]` refuse such a code with
`core.ErrInvalidInput` (`400` / `10001`).

**What a consumer must do.** Nothing, if your codes look like `USDT`,
`INPUT_TOKEN`, `USDT-late` or `USDC.e` -- every code in this repository's
presets, examples and fixtures already does. A code with whitespace or any
non-ASCII character must be renamed before it is created;
existing `currencies` rows are not re-validated, but a stored code that
breaks the rule can no longer be quoted or exchanged (`FixedRate.Validate`
rejects it), so rename such a row before relying on `Exchange` for it.

### `core.DecodeConversionQuotes`: decimal fields must be JSON strings

**Landed (2026-10-09 security review I-a).** `source_quantity`, `rate` and
`target_amount` are accepted only as JSON strings -- the spelling
`EncodeConversionQuotes` writes. A bare number (`"rate":1000`), `null`, or an
absent field used to parse (and an absent quantity read as zero); it is now
`core.ErrInvalidInput`. Since metadata participates in the idempotency
payload comparison, two spellings of one quote compared unequal.

**What a consumer must do.** Build the metadata value with
`core.EncodeConversionQuotes` instead of hand-written JSON. No released
version ever stored a number spelling.

### `GET /holder/transactions` / `ListHolderTransactions`: undecodable stored quotes are `core.ErrCorruptData` (`500` / `19001`)

**Landed (2026-10-09 security review M-1).** A journal whose stored
`metadata["conversion_quotes"]` fails `core.DecodeConversionQuotes` -- which
only direct SQL or a bug can produce, the write path runs the same decoder --
still fails the whole page (a statement silently missing a charge's
explanation is the failure that surface exists to prevent), but it is now
classified as the new sentinel `core.ErrCorruptData`, mapped to the new
bizcode `bizcode.CorruptData` = `19001`, HTTP `500`, **not** retryable (new
band `19000`-`19099`). It used to surface as `core.ErrInvalidInput` /
`400` / `10001`, which blamed the caller's request for a stored row. The
error text names the journal by uid, not by its internal id.

**What a consumer must do.** A client that treated `10001` from this endpoint
as "my request was malformed" should expect `19001` instead and route it to
an operator: the named journal's metadata needs repair. Library-mode callers
match `errors.Is(err, core.ErrCorruptData)`; `core.IsRetryable` reports false.

### `core.Round` and `core.ConvertAt` return `(decimal.Decimal, error)`

**Landed (Wave 5 recheck R-4; invariant I-70).**

    core.Round(d, exponent, mode)                    decimal.Decimal
    -> core.Round(d, exponent, mode)                 (decimal.Decimal, error)

    core.ConvertAt(amount, rate, targetExp, mode)    decimal.Decimal
    -> core.ConvertAt(amount, rate, targetExp, mode) (decimal.Decimal, error)

**What a consumer must do.** Take the second return value. The error is
`core.ErrInvalidInput` and is only ever returned for an amount outside what
`NUMERIC(30,18)` can hold — the same bound I-70 already applied at every
`*Input.Validate`. Any amount that round-tripped through this ledger before
still rounds and converts exactly as it did.

**Why the signature had to change.** `Round`'s doc comment used to say
"Round never fails". It did not fail; it failed to come back. Rounding is
precisely the operation a pathological magnitude cannot survive: rescaling
`1E999999999` to two decimal places multiplies its coefficient by
`10^1000000001`. Measured: no return after three seconds. A helper with no
error return can only panic or silently truncate in that situation, and for
an amount neither is acceptable — so it returns an error.

`core.Allocate`, `core.Delta` and `core.EncodeAmount` already returned an
error and gained the same check without a signature change.


### `core.BookingReader` gains `BookingsForDepositIdentity`

**Landed (Wave 5 re-check, W5-onchain-ops-2; audit
`docs/audits/2026-09-03-independent-review/recheck/money-out.md` N-1;
invariant I-71.)**

    core.BookingReader + BookingsForDepositIdentity(ctx, chainID int64, txHash string, txLogSeq int32) ([]Booking, error)

**What a consumer must do.** Using `postgres.NewBookingStore` (what
`ledger.New` does): nothing, it implements the method. Implementing
`core.BookingReader` by hand: return every booking whose `metadata` carries
that `(chain_id, tx_hash, txlog_seq)` triple, unpaginated and unfiltered by
status. Returning nothing unconditionally disables a mint fence -- the
deposit path asks this before crediting, to find out whether another booking
already holds the transfer it is about to book.

**Schema, in the same change**: migration `032` adds
`uq_bookings_deposit_identity`, a unique index over those three metadata
values. A deployment carrying duplicate deposit identities will fail to
apply it -- those rows are the defect it exists to prevent; the migration
header carries the query that finds them.

**Severity note.** This does not require a database credential. `POST
/api/v1/bookings` takes a **write**-scope API key and lets the caller choose
the classification, the amount, the channel name and the whole metadata map,
so the duplicate row is one authenticated HTTP call away, and the recheck
job does not distinguish where a booking came from. Audit who holds
write-scope keys.

**Operational consequence of the index**: a booking created by anything
other than the ingestion path can now hold a real transfer's identity first,
and the honest ingestion will then fail to book that deposit. It is not lost
silently -- the sighting is dead-lettered under the new bounded reason
`identity_already_booked`, naming the booking in the way, counted by
`ledger_deposit_ingest_dead_lettered_total`, and replayable once the
squatter is resolved (docs/RUNBOOK.md §18).

### Migration `032` also bounds the FIRST write to `chain_cursors`

**Landed (Wave 5 re-check, W5-onchain-ops-2; audit
`docs/audits/2026-09-03-independent-review/recheck/onchain-ops.md`;
invariant I-67.)**

Migration `029` bounded how far one write may MOVE a cursor. The branch that
CREATES one -- a newly configured chain, or one whose row an owner deleted --
was unbounded, so the application role could start a chain at any block and
make every deposit below it invisible to every code path.

**What a consumer must do.** Nothing, unless a chain is started above block
100,000 (the same cap one write may advance by). The watcher never does that
by itself: with no cursor it starts at genesis and walks up in
`WithMaxBlocksPerScan` windows. A deployment on an established chain that
does not want to scan from genesis must now seed the cursor through
`ledger_seed_chain_cursor(chain_id, block, reason)` -- owner-only, reason
mandatory, forensic row -- instead of a raw `INSERT`. The guard names the
function in its error, and docs/RUNBOOK.md §9's install section has the
exact call.

### Migration 029 (`029_insert_path_guards`): appended rows are guarded and recorded

**Landed (Wave 5, `docs/plans/2026-09-03-wave5-contract.md` §0 R3-1;
invariants I-66, I-67).** Schema / data break: a migration a consumer must
run, plus writes the database now refuses that it previously accepted.

**Why it exists.** Every guard and every audit trigger in migrations 001-028
fired on `UPDATE` or `DELETE`; the only INSERT-time trigger in the whole
schema was the per-currency balance check. So for every configuration and
state table, an appended row of legal shape was neither refused nor recorded.
Measured as a real `ledger_app` over a socket during the 2026-09-03
independent review, two appended `entry_template_lines` made every subsequent
honest deposit render at twice its amount with a genuine signature on it,
while reconciliation, `verify` and `SolvencyCheck` all reported healthy and
`config_table_changes` stayed empty.

**What a consumer must do.** Run the migration. Then, if you write to any of
these tables outside this library -- fixtures, seed scripts, backfills,
repair runbooks -- adjust them:

| Table | New rule at INSERT | What to change |
|---|---|---|
| `entry_template_lines` | a line may only be written by the transaction that created its `entry_templates` row | write the template and its lines together (what `TemplateStore.CreateTemplate` already does). An owner-run repair must set `ledger.repair_template_lines` to `on` transaction-locally first |
| `bookings` | `status` = the classification lifecycle's `initial`; `journal_id` NULL; `settled_amount` 0 | create the booking, then `UPDATE` it into the state you want -- the guard on UPDATE already permits exactly that |
| `reservations` | `status` = `active`; `settled_amount` 0; `journal_id` NULL | same |
| `ledger_attestations` | `seq` = chain head + 1; `prev_root` = the head's `root_hash` (seq 1 links to `core.GenesisRoot`); `prev_root` / `root_hash` / `batch_digest` 32 bytes; `signature` and `key_id` non-empty | build attestations through `AttestationService` / `postgres.AttestationStore`; placeholder or out-of-order rows are refused |
| `chain_cursors` | `last_scanned_block` never decreases and never advances more than 100,000 in one write; no other column may change | advance through `SetChainCursor`; rewind through `ledger_rewind_chain_cursor(chain_id, to_block, reason)`, which is owner-only |

**Capacity.** Twelve tables now write a `config_table_changes` row when a row
is CREATED, not only when it changes -- including `bookings`, `events` and
`reservations` at business rate. `journals` is the named exception. If you
size or retain that table, re-size it.

**New owner-only operations** (no `ledger_app` grant, by design -- a repair
capability in the leaked credential's hands is the attack with a nicer name):

    ledger_rewind_chain_cursor(chain_id bigint, to_block bigint, reason text)
    ledger_discard_attestations_from(seq bigint, reason text) -> bigint

Both require a non-empty reason, both write a `config_table_changes` row, and
both fail loudly rather than reporting success having done nothing.

### `service.WithRescanLookback` changes the forward scan's window by default

**Landed (Wave 5; invariant I-67).** Behavioural, not a compile break.

Every forward-scan tick now re-covers the last **128 blocks** below the safe
tip regardless of where `chain_cursors.last_scanned_block` stands. Previously
the window was exactly `cursor+1 .. safeTip`, and a caught-up chain scanned
nothing at all.

**What a consumer must do.** Nothing, unless the extra RPC matters: this is
one additional bounded `getLogs` per tick per chain, and re-ingesting a
sighting is a no-op (`IngestDeposit` is idempotent on
`deposit-{chain}-{tx}-{seq}`). Set `service.WithRescanLookback(0)` to restore
the old window, or a larger value to widen the recovery. `ledger.EnableOnchain`
consumers pass it the same way as any other `service.OnchainOption`.

**Why it is on by default.** The scan never looked back, so a single forged
cursor advance made every real deposit in the skipped window permanently
invisible -- no booking, event, journal or entry, therefore nothing any
reconciliation check can see, while the funds are still swept into treasury.
The database can bound and record such an advance (029) but cannot undo one.

### `core.Metrics` gains four onchain-operability methods

**Landed (Wave 5, W5-onchain-ops; audit
`docs/audits/2026-09-03-independent-review/onchain-ops.md` C-2 / M-3 / M-8).**

    core.Metrics.DepositIngestDeadLettered(chainID int64, reason string)
    core.Metrics.DeadLetterBacklog(count int64, oldestAge time.Duration)
    core.Metrics.SweepOrphanedBroadcast(chainID int64)
    core.Metrics.ChainCursorAdvanceAge(chainID int64, age time.Duration)

**What a consumer must do.** Embedding `core.NoopMetrics` (the pattern
`core.Metrics`' doc comment recommends): nothing, the four no-op methods come
with it. Implementing the interface by hand: add the four methods, or switch
to embedding. `observability.PrometheusMetrics` already implements them and
registers `ledger_deposit_ingest_dead_lettered_total`,
`ledger_dead_letters_unbooked`, `ledger_dead_letter_oldest_age_seconds`,
`ledger_sweep_orphaned_broadcast_total` and
`ledger_chain_cursor_advance_age_seconds`.

**Why they exist.** The first two make a dead-lettered deposit — a real
on-chain transfer this ledger decided never to book — visible at all; before
them its only trace was a row nothing read plus a log line that lands in
`core.NopLogger()` by default. The third counts the one condition that blocks
a chain's outbound collection indefinitely. The fourth is the watcher
liveness signal `chain_cursor_lag_blocks` cannot be, because that gauge
freezes rather than climbs when the RPC endpoint is down. All four have
triage entries in `docs/RUNBOOK.md` §14 / §18.

### `service.DeadLetterRecorder` gains a read half, and `postgres.IngestDeadLetterStore.ListDeadLetters` is paginated

**Landed (Wave 5, W5-onchain-ops; audit C-2).**

    service.DeadLetterRecorder + GetDeadLetter(ctx, uid) (core.IngestDeadLetter, error)
                               + ListDeadLetters(ctx, cursor string, limit int32) ([]core.IngestDeadLetter, string, error)
                               + CountUnbookedDeadLetters(ctx) (int64, time.Time, error)

    postgres.IngestDeadLetterStore.ListDeadLetters(ctx, limit int32) ([]core.IngestDeadLetter, error)
    -> postgres.IngestDeadLetterStore.ListDeadLetters(ctx, cursor string, limit int32) ([]core.IngestDeadLetter, string, error)

**What a consumer must do.** Passing `postgres.NewIngestDeadLetterStore(pool)`
(what `ledger.EnableOnchain` does): nothing but update call sites of
`ListDeadLetters`, which now takes a cursor and returns a next-cursor
(`""` = first page / exhausted). Implementing `DeadLetterRecorder` by hand:
implement the three new methods — they are what makes the queue readable,
countable and replayable.

`core.IngestDeadLetter` also gains two fields, `Booked bool` (recomputed per
read: whether the deposit was credited in the end) and
`Sighting core.DepositSighting` (the recorded payload, which is what a replay
re-drives). Additive; only a consumer constructing the struct by hand with
positional fields is affected.

### `service.Onchain.RunPendingRecheckOnce` / `RunReorgRecheckOnce` return an error

**Landed (Wave 5, W5-onchain-ops; audit M-9).**

    (*service.Onchain).RunPendingRecheckOnce(ctx)  ->  ... error
    (*service.Onchain).RunReorgRecheckOnce(ctx)    ->  ... error

**What a consumer must do.** Handle (or explicitly discard) the returned
error. Both used to return nothing, which made an ops-triggered recheck that
failed indistinguishable from one that found nothing to do — and, since the
library's default logger is `core.NopLogger()`, usually completely silent.
`RunWatchOnce` and `RunSweepOnce` already returned errors; this makes the
four consistent.

### `core.TokenConfig.Validate` refuses `Decimals > 18` (was 36)

**Landed (Wave 5, W5-onchain-ops; audit M-2).**

**What a consumer must do.** Nothing, unless a `TokenConfig` really is
configured above 18 — in which case that configuration was never usable: a
ledger currency's `Exponent` caps at 18 (`core.CurrencyInput.Validate`), so
every deposit of such a token carrying a fraction was refused with
`ErrPrecisionExceeded`, dead-lettered, and scanned past. `Onchain.Run` also
now refuses to start when a token's `Decimals` exceeds the exponent of the
currency it books into (`service.Onchain.ValidateTokenPrecision`, additive);
a push-only consumer that never calls `Run()` should call that method at
startup.

### `service.ReconcileQuerier` gains `CorruptReversalLinks`

**Landed (Wave 5, W5-money-misc; independent review `money-out.md` M-2;
invariant I-51).**

    CorruptReversalLinks(ctx context.Context, pageLimit int) ([]CorruptReversalLink, error)

**Who this breaks**: only a consumer that implements `service.ReconcileQuerier`
itself — a test double, or a store that is not this repo's
`postgres.ReconcileAdapter`. Consumers that build the reconciliation service
the ordinary way (`ledger.New`, or `postgres.NewReconcileAdapter`) get the new
method with the rest of the adapter and need to do nothing.

**What to do**: implement it. It backs the new `reversal_chain_integrity`
check, which scans for journals carrying `reversal_of = O` that are not
reversals of `O` — the forged link that made `ReverseJournalFraction(J, 1, 1)`
reverse half of `J` and return `nil`. Return up to `pageLimit` violations,
oldest-first is not required. Returning an error is honest and safe: the check
reports it as a Finding with `Passed=false, Complete=false`, never as a pass.
**Do not stub it as `return nil, nil`** — that reads as "every reversal chain
in this deployment is sound", which is the one answer an implementation that
cannot look must not give.

The check itself is additive: `RunFullReconciliation` now returns 16 checks
without an `AuthVerifier` wired and 17 with one. A consumer asserting on the
number of checks in a report has to move that number.

### Every amount-bearing `Validate()` refuses an amount `NUMERIC(30,18)` cannot store

**Landed (Wave 5, invariant I-70).** Not a signature change: a runtime one.
Any amount needing more than 12 integer digits or more than 18 fractional
digits is now `core.ErrInvalidInput` at the `core` boundary, from
`JournalInput`, `ReserveInput`, `SettleInput`, `SettlePartialInput`,
`AddPendingInput`, `ConfirmPendingInput`, `CancelPendingInput`,
`CreateBookingInput`, `TransitionInput`, `AccountPolicyInput`,
`DepositSighting`, `SweepPolicy` and `TokenConfig` — and therefore from
`ExecuteTemplate`, whose amounts reach `JournalInput.Validate` through
`EntryTemplate.Render`.

**What a consumer must do.** Almost certainly nothing: the bound is the
storage column's own width, so every amount that previously round-tripped
still passes. Two cases change:

- An amount that used to be accepted by `Validate` and then rejected by
  Postgres (`numeric field overflow`) is now rejected earlier, by `core`,
  with `ErrInvalidInput` instead of a driver error. Code matching on the
  Postgres error text needs to match `core.ErrInvalidInput` instead.
- An amount in scientific notation with a large exponent used to be
  accepted by `Validate` and then **not return at all**. `1E999999999`
  parses in microseconds because `shopspring/decimal` is lazy, and only
  expands when something renders it — measured, `PostJournal` did not
  return after ninety seconds, burning CPU in `math/big`. That is now a
  58µs `ErrInvalidInput`. If a consumer was sending such values, they were
  hanging, not succeeding.

Found by `FuzzJournalValidate` inside the 30-second budget CI already runs.
Reachable in library mode with nothing in front of it, and over HTTP through
the inbound webhook adapter (`channel/onchain.EVMAdapter.ParseSighting`
parses the raw body's amount directly; `server.parseWireAmount`, which
refuses `e`/`E` as a wire-format rule, is not in that path).

### `postgres.NewPendingStore` takes a `core.VerifiedBalanceReader`, and `ConfirmPending` refuses to run inside `RunInTx` when it is set

**Landed (Wave 4, contract §7.20; invariant I-64).**

    postgres.NewPendingStore(pool, ledger, classStore)
    -> postgres.NewPendingStore(pool, ledger, classStore, verifiedBalance core.VerifiedBalanceReader)

**What a consumer must do.** Through `ledger.New`: nothing. It supplies
`postgres.VerifiedBalanceStore` exactly when `ledger.WithAttestor` was called,
and `nil` otherwise. Constructing `PendingStore` directly: pass the same
reader you pass `postgres.NewReserverStore`, or `nil` to keep the previous
entries-only behaviour. The parameter is positional rather than a chained
option deliberately -- an option can be forgotten, and forgetting this one
silently disables the only check between a forged pending entry and spendable
balance.

**The run-time half, which is the part that can break a working deployment.**
With a `core.Attestor` configured, `ConfirmPending` called on a
transaction-bound clone -- i.e. from inside a `ledger.Service.RunInTx`
callback -- now returns `core.ErrInvalidInput` instead of posting. Verifying
the pending dimension may be a remote call, and `financial.md` forbids those
inside an open transaction; degrading to the ungated path instead would make
the same call gated or not depending on how it was composed, with nothing in
the result saying which.

    // before: worked, ungated
    svc.RunInTx(ctx, func(tx *ledger.Service) error {
        _, err := tx.PendingBalanceWriter().ConfirmPending(ctx, in)
        return err
    })

    // after: confirm first, then open the transaction for your own writes
    if _, err := svc.PendingBalanceWriter().ConfirmPending(ctx, in); err != nil {
        return err
    }
    svc.RunInTx(ctx, func(tx *ledger.Service) error { /* your writes */ })

`CancelPending` is unaffected and still composes inside `RunInTx` (it creates
no spendable balance, so it has no verification term). Deployments that never
call `ledger.WithAttestor` are unaffected entirely. Same guard, same reason as
`ReserverStore.Reserve`'s `RequireVerifiedBalance`.

### `(*ledger.Service).Worker(cfg)` returns `(*service.Worker, error)`

**Landed (E-M5 / B-M6).**

    worker := svc.Worker(cfg)
    -> worker, err := svc.Worker(cfg)

**What a consumer must do.** Capture the error. The only case that errors is
calling `Worker` from inside a `RunInTx` callback -- previously this built a
worker half-bound to the transaction, silently, and it started, logged
"worker: started", and failed every expiration tick against a closed
transaction forever. `docs/api-surface.txt` records the new signature
(`ledger.Service.Worker = method (cfg service.WorkerConfig) (*service.Worker,
error)`); README's own Quick Start went uncorrected across this change
(2026-09-03 consumer audit F-C2) -- if you copied `worker := svc.Worker(...)`
from an older revision of this repository's README rather than from this
file, that is why it no longer compiles.

### `(*service.Worker).Subscribe(handler)` returns `error`

**Landed (E-M1).**

    worker.Subscribe(handler)
    -> if err := worker.Subscribe(handler); err != nil { ... }

**What a consumer must do.** Check it. The only case that errors is calling
`Subscribe` after `Run` has already started -- previously this only logged
(Error level), and under the library's default `core.NopLogger` that line
went nowhere, so a handler registered after `Run` silently never fired.
`docs/api-surface.txt` records the new signature (`service.Worker.Subscribe
= method (handler func(context.Context, core.Event) error) error`).

### `(*service.Worker).Run` refuses to start under the default silent logger

**Landed (E-M1 / I-M11).** A **runtime behavior change**, not a signature
change -- no entry in `api-surface.txt`, but load-bearing for any deployment
that never called `ledger.WithLogger`.

A `Worker` built from a `Service` constructed `ledger.New(pool)` with no
`WithLogger` option now has `Run` return an error immediately, before
starting any job:

    service: worker: refusing to start with the default silent logger: ...

**What a consumer must do.** Pass `ledger.WithLogger(...)` at `ledger.New`
(recommended -- every worker signal, including this one, travels over
`core.Logger` and nowhere else, so a worker booted under `NopLogger` used to
be indistinguishable from outside from one that never started at all), or
opt into the previous silent behavior explicitly with
`ledger.WithSilentWorker()` / `(*service.Worker).AllowSilent()`. A consumer
wired per an older revision of this repository's README Quick Start (no
`WithLogger`) previously ran with zero output and background jobs that
never advanced; it now fails fast at `Run` instead (2026-09-03 consumer
audit F-C2b).

### `server.New`, `server.NewWithConfig` drop the `snapshotter` and `systemRollup` parameters

**Landed (2026-08-29 review, MJ-5).**

    server.New(..., reconciler, snapshotter, systemRollup, queries, ...)
    -> server.New(..., reconciler, queries, ...)

`server.Deps.Snapshotter` and `server.Deps.SystemRollup` are removed with
them. The HTTP layer never consumed either one -- both drive the background
Worker, which a composition root assembles separately -- so the parameters
were dependencies the constructor demanded and dropped on the floor. A caller
of the positional constructors deletes the two arguments; a caller of
`server.NewFromDeps` deletes the two struct fields. Nothing else changes: the
Worker still takes them where it always did.

Prefer `server.NewFromDeps(cfg, deps)` at new call sites -- twenty-one
positional interface parameters give the compiler nothing to catch a
transposition with, which is why `Deps` exists.

### `onchain.New` returns an error

**Landed (2026-09-02 deep audit, backend remediation).**

    onchain.New(signingKey []byte) *EVMAdapter
    -> onchain.New(signingKey []byte) (*EVMAdapter, error)

The adapter used to accept a signing key of any length, including empty, and
then verify inbound webhook HMACs against it -- an empty key makes every
forged callback verify. It now refuses a key shorter than the minimum and
says so at construction, which is the only place a deployment can still fix
it. Callers add error handling; a deployment whose key was too short was
never actually verifying anything and must now supply a real one.

### `core.JournalQuerier.ListRecentJournals`, `core.Sweeper.ReplacementGasPrice`, `service.AttestationStore.RecordAnchorObservation` / `HighestObservedAnchorSeq`, `service.ReconcileQuerier.PeriodCloseViolations`, `service.RollupQueuer.CountStuckRollups`

**Landed (2026-09-02 deep audit: W1-onchain, D-tamper, D-lock, D-ops).** Six
methods added to five existing exported interfaces. Go has no sealed
interfaces, so a hand-written implementation of any of them stops compiling
until the method is added; the `postgres` adapters this repository ships
implement all six, so a consumer using them needs no change.

What each is for, since an implementor has to make it mean something:

- `ListRecentJournals(ctx, limit) ([]Journal, error)` -- newest-first sample
  of journals. Required by attestation verification and reconciliation, both
  of which must see the most recent rows; the ascending `ListJournals` page
  they used before could never contain a freshly forged one.
- `ReplacementGasPrice(ctx, chainID, signerNonce, priorTxHash)` -- the gas
  price a replacement sweep transaction must pay for the given nonce.
  Returning a price that does not exceed the stuck transaction's leaves the
  sweep stuck.
- `RecordAnchorObservation(ctx, seq, head)` / `HighestObservedAnchorSeq(ctx)`
  -- the local record of anchor sequence numbers already seen, which is what
  makes an anchor rollback detectable. An implementation that forgets
  (returns 0) disables rollback detection silently.
- `PeriodCloseViolations(ctx, pageLimit)` -- journals dated into a closed
  period. Reconciliation reports it as a check; an implementation returning
  an empty slice reports a clean ledger it did not verify.
- `CountStuckRollups(ctx)` -- balance-rollup queue items that exhausted their
  retry budget, exported as a gauge. Zero means "the queue is healthy", so a
  stub that returns zero is an alert that never fires.

### `anchordev.NewLocalFileAnchor` -> `anchordev.NewLocalFileAnchorForDevelopment`

Renamed, no compatibility shim. The local-file anchor writes to the same
machine as the database it exists to be independent of, so a deployment that
reached for the shortest constructor name got an anchor that a compromised
host can rewrite alongside the ledger. The name now says so at every call
site, which is the only place the mistake is visible.

Consumers: rename the call. Nothing else changes.

### `anchortest.Check`, `anchortest.RunConformance`, `anchortest.Skipped`

Each gains a trailing `opts ...Option`. Source-compatible for existing calls
(a variadic added to the end); a consumer that stored one of these in a
function variable of the old type must widen that type.

The options exist so an anchor implementation can hand the suite an
out-of-band write (`WithOutOfBandWrite`) and have the tamper and
head-rollback phases actually run instead of being skipped -- a conformance
run that skips the phases that matter must not read as a pass.

### `postgres.Migrate` and `ledger.Migrate` gain `opts ...MigrateOption`

`Migrate(databaseURL string)` becomes
`Migrate(databaseURL string, opts ...MigrateOption)`, with a new
`postgres.MigrateContext(ctx, databaseURL, opts...)`,
`WithMigrateLogger` and `WithMigrateLockBudget`. Source-compatible.

Run-time behaviour DOES change: the cluster migration lock is now a bounded
poll (5-minute default budget) rather than a blocking `pg_advisory_lock`, so
a stuck `Migrate` elsewhere in the cluster now fails with an explanatory
error instead of hanging every other `Migrate` forever.

Consumers: no action for a normal install. A migration window longer than
five minutes needs `WithMigrateLockBudget`; routing "waiting for the cluster
migration lock" into your own logs needs `WithMigrateLogger`.

Also part of the same install path (D-M2, amended by M-5): `Migrate` now runs
`001` on its own and then runs `002..N` on a single connection it has switched
to `ledger_owner` (`SET ROLE`) — not by granting the migrating credential
`ledger_owner`'s privileges, which would elevate every other session holding
that credential for the length of the run. Where the credential cannot yet
switch roles, `Migrate` grants itself `ledger_owner WITH SET TRUE, INHERIT
FALSE` for the run and revokes it on every exit path.

⚠️ **`Migrate` now refuses to run while another session is connected as the
migration credential** (non-superuser path only). A credential that can act as
`ledger_owner` is one any session holding it can `SET ROLE` to, so a
single-credential deployment is refused rather than silently tolerated: the
error names the session count from `pg_stat_activity` and the remedy. **This
breaks in-process migration on a live pod that shares one credential with its
own pool** — the shape every `examples/*/main.go` warns about. Fix it with a
separate `MIGRATE_DATABASE_URL`, by migrating as a deploy step before the
application starts, or by migrating on a superuser / `ledger_owner`
connection, which arranges nothing and is not subject to the check.

Two more shapes need action: running `Migrate` as a third-party role that can
neither `SET ROLE ledger_owner` nor grant itself that (no ADMIN OPTION) now
fails up front with the three ways out listed, where it previously died at
`002` with a bare `42501` and left the database marked dirty; and on the
non-superuser path `002..N` execute *as* `ledger_owner`, so migration `007`
can no longer use the runner's own `CREATEROLE` to strip a privileged
attribute off a pre-existing `ledger_owner`/`ledger_app`/`ledger_ro` — it
stops the install and asks for a superuser connection instead. A fresh install
is unaffected by the last.

### `core.Metrics.BalanceDrift`, `core.Metrics.NegativeBalanceDetected`, `core.Metrics.ReconcileGap`, `core.Metrics.ReservedAmount` take a currency uid

**Landed (H-M9 / I-M1).** These four methods took `currencyID int64` — an
internal `currencies.id`. I-18 forbids an internal primary key in a `core`
interface, and the library's own Prometheus implementation published it as the
label `currency_id`, welding operator dashboards to a key that does not
survive a dump/restore. The parameter is now the currency **uid**.

Re-signed with them, because an interface change is a change to every
implementation of it: `core.NoopMetrics.BalanceDrift`,
`core.NoopMetrics.NegativeBalanceDetected`, `core.NoopMetrics.ReconcileGap`,
`core.NoopMetrics.ReservedAmount`,
`observability.PrometheusMetrics.BalanceDrift`,
`observability.PrometheusMetrics.NegativeBalanceDetected`,
`observability.PrometheusMetrics.ReconcileGap` and
`observability.PrometheusMetrics.ReservedAmount`.

Consumers implementing `core.Metrics` by hand must update those four
signatures; consumers embedding `core.NoopMetrics` (the documented way) only
need to update the methods they actually override.

**Operators**: the Prometheus series for these four now carry `currency_uid`
instead of `currency_id`. Dashboards, recording rules and alert rules that
group or filter on that label must be updated — the old label simply
disappears, so a rule referencing it silently matches nothing.

### `core.Metrics` grows from 32 to 41 methods

**Landed (I-M1 / I-M8 / I-M10 / B-m10).** New: `JobTickCompleted`,
`JobTickFailed`, `JobTickSkippedLocked`, `JobPanicked`, `StuckRollups`,
`PendingEvents`, `AttestationBatchResult`, `AnchorPublishResult`,
`AnchorLagSeqs`.

Go has no sealed interfaces, so a hand-written `core.Metrics` implementation
stops compiling until all nine are added. **Embed `core.NoopMetrics`** — that
is what it is for, and it is why this class of change is survivable at all.

Also here: `LedgerStore` / `ReserverStore` / `BookingStore` gain a chained
`WithMetrics(core.Metrics)` (defaulting to `core.NopMetrics()`), which
`ledger.New` wires automatically. Two of the new methods
(`PendingEvents`, `ReservedAmount`) have no production call site yet and are
registered as such in `observability/emission_coverage_test.go` — they emit
nothing today, so they carry no alerting surface.

### `delivery.NewLocalDispatcher` and `service.NewLockedJob` take a `core.Metrics`

**Landed (I-N12 / I-M8).**

    delivery.NewLocalDispatcher(poller, logger)              -> (poller, logger, metrics)
    service.NewLockedJob(name, fn, pool, logger)             -> (..., logger, metrics)

`nil` is accepted and means `core.NopMetrics()`. Only direct constructor
callers are affected — going through `ledger.Service.Worker()` /
`service.Worker.Subscribe` needs no change, since the facade supplies it.

### `metadata` and `source` now have upper bounds (lead addendum)

`core.MaxSourceLen` (256), `core.MaxMetadataKeys` (64),
`core.MaxMetadataKeyLen` (128), `core.MaxMetadataValueLen` (2048),
`core.MaxMetadataTotalLen` (16384). Every write input that carries those two
free-form fields (`JournalInput`, `CreateBookingInput`, `TransitionInput`,
the three pending inputs) rejects a value over the bound with
`core.ErrInvalidInput` / HTTP 400.

Purely additive symbols, but a **behavior change**: a library-mode consumer
that was storing very large metadata now gets an error where it previously
got a write. The HTTP surface was already bounded by `Config.MaxBodyBytes`,
so an HTTP caller within the body limit is unaffected. The bounds are
generous by design — nothing in the presets or examples comes within an
order of magnitude — because they exist against pathology on the
append-only tables, not as a business rule.

### `core.HolderReader.ListHolderHolds` is paginated (H-m9)

`ListHolderHolds(ctx, holder)` → `ListHolderHolds(ctx, holder, cursor string,
limit int32) ([]HolderHold, string, error)`. It returned every outstanding
hold with no `LIMIT` and no cursor, so one holder with a runaway number of
active reservations produced an unbounded response body from an unbounded
scan — a collection endpoint outside api-contract.md §6's shape entirely.

Consumers implementing `core.HolderReader` must update the method, and the
adapter method `postgres.LedgerStore.ListHolderHolds` changed with it (a
consumer calling the store directly rather than through the port passes the
two new arguments and reads the extra return value).
`GET /holder/holds` gains `cursor` and `limit` query parameters (defaults 20,
max 100) and its `next_cursor` is now a real value instead of always null —
a client that read the whole list in one call must page.

### `GET /journals`, `GET /entries`, `GET /audit/journals` now page newest first (H-m3)

`ListJournalsCursor`, `ListEntriesByAccount`, `ListJournalsByAccount` and
`ListJournalsByTimeRange` changed from `id > cursor ORDER BY id ASC` to
`id < cursor ORDER BY id DESC`. docs/openapi.yaml already described
`GET /journals` as "descending id", and the holder surface's own journal
pagination always was descending — so the documented direction was the one
nothing implemented, and a consumer building a "most recent activity" list
got the oldest page with the cursor walking away from the present.

**Run-time behavior change, not a compile break.** A consumer that renders
these pages in arrival order will see the order invert. Cursor handling does
not change (still an opaque string from `next_cursor`); a consumer that
decoded the cursor and reasoned about it as "the largest id seen" must stop
(it was never a documented value). The queue-shaped lists
(`GET /bookings`, `GET /events`, `GET /deposits/reviews`) deliberately stay
oldest-first, and every endpoint's direction is now stated in its openapi
summary and in docs/api.md's Pagination section.

### `server.PagedResponse` on `GET /holder/balances` and `GET /holder/holds` (H-m4)

Both routes used to answer `{"list": [...]}` with **no** `next_cursor` key.
They now answer `{"list": [...], "next_cursor": null}`, like every other list
endpoint (api-contract.md §6 wants one comparable sentinel). A consumer that
distinguished these two routes by the absence of the key must switch to
`next_cursor === null`.

### `POST /journals/{uid}/reverse` rejects `idempotency_key` (H-M3)

The body field was documented as `required` and silently discarded: the real
key is derived server-side as `reversal:{uid}:{reason}`. Sending it — in the
body, or via the `Idempotency-Key` header, which the alias middleware folds
into the body — is now answered with `400` instead of accepted and ignored.
Callers that need to choose the key use `POST /journals/{uid}/reverse-partial`
with `num` = `den` = 1.

### `Booking.expires_at` is `null`, not `""` (H-M2)

`bookingResponse.ExpiresAt` changed from `string` to `*string`, so a booking
with no expiry serializes `"expires_at": null` rather than an empty string. The
key is still always present (it remains in the spec's `required`). A consumer
that fed this field to a date parser was already failing on the empty string;
one that compared it to `""` to mean "no expiry" must compare to `null`.

### `GET /snapshots`, `GET /entries`, `GET /balances/{holder}` parameter names (H-M1)

No Go behavior changed — `docs/openapi.yaml` was wrong, and any client
generated from it was broken. The spec now matches the handlers:
`/entries` takes `currency_uid` (not `currency`); `/snapshots` takes
`currency_uid`, `start`, `end` (not `currency`, `from`, `to`), all four
required; `/balances/{holder}` documents its **required** `currency_uid`, which
it always demanded. Clients generated from an earlier spec must be regenerated.

### Business code `14011` added (E-M9)

`core.ErrUnknownAuthKey` used to resolve to `19999` / HTTP 500, which
`bizcode.Retryable` calls retryable while `core.IsRetryable` calls it
non-retryable. It now resolves to `14011` / HTTP 422, non-retryable in both.
Retry logic that switched on the exact code `19999` to handle this case must
match `14011`; logic that asks `bizcode.Retryable(code)` is unaffected except
that it now returns the correct answer.

### `server.Config.Logger`, `server.HolderConfig.Logger` added (I-N15)

Purely additive fields, but they change where the HTTP layer's logs go: the
access log and the holder-token / deposit-review audit lines now use the
injected `core.Logger` (default `slog.Default()`) instead of the package-level
`slog`. A log pipeline that captured them via `slog.Default()` keeps working
until a logger is injected. Also: `httpx.Error` logs 4xx at Info and 503 at
Warn instead of Error, and the holder-token mint line no longer contains the
holder id.

### Outbound webhook timestamps are UTC (H-M4)

The outbound event payload is now serialized by `internal/wirejson`, the same
encoder the HTTP surface uses. On a deployment whose process TZ is not UTC,
`occurred_at` (and any other timestamp) changes from a local offset such as
`2026-09-02T12:00:00+08:00` to `2026-09-02T04:00:00Z`. Same instant, and it is
what `api-contract.md` §5 always required; a subscriber that string-compared
the previous rendering must parse instead.

### Migration `028`: signed reservation discharge claims (schema + gated-hold behaviour)

**Landed (2026-09-03, Wave 4, remediation contract §7.18;
`docs/INVARIANTS.md` I-65.)** No Go symbol was removed or re-signed --
`postgres.ReserverStore.WithAuth` and `.SetLogger` are additive, and
`ledger.WithAttestor` keeps its signature. This entry is here under kind 3
(schema / data) and for one **run-time** behaviour change.

**What a consumer must do.** Run migration `028`. It adds `auth_digest`,
`auth_signature` and `auth_key_id` (`NOT NULL DEFAULT ''`) to
`reservation_operation_receipts` and `reservation_settlement_legs`. Existing
rows are not backfilled and need no backfill -- an empty signature means
"this claim is not trusted", which produces exactly the pre-028 hold. Both
tables' `created_at` is now written explicitly by the application when the
claim is signed (the digest covers it) instead of defaulting to `now()`;
same instant to microsecond resolution, but a consumer that queried those
columns expecting a strictly server-assigned clock should know it is now
application-assigned on the signed path. Nothing outside those two tables
changes, and no HTTP field changes.

**The run-time change, and who sees it.** Only a consumer that BOTH calls
`ledger.WithAttestor` AND sets `core.ReserveInput.RequireVerifiedBalance`:
for those calls, a legitimate `Settle` / `SettlePartial` / `Release` /
`FinalizeSettlement` now discharges the hold **immediately** instead of at
`ExpiresAt`. That is strictly more permissive than the rule migration `025`
shipped -- so if you have code that depended on the funds staying held until
expiry (a de-facto cooldown, say), it no longer does. Everyone else is
unaffected: without `WithAttestor` the gate runs the same query with the
same result, and the ungated `Reserve`, `HeldAmount` and
`GetBalanceBreakdown` were never involved.

**One asymmetry worth planning around.** A discharge claim written from
inside your own transaction (`Settle`/`Release` on a store bound by
`ledger.Service.RunInTx`) cannot be signed -- there is no safe point to call
a possibly-remote `Attestor` inside an open transaction -- so those
reservations keep holding until expiry even with signing on. Call those four
operations on the top-level `Service` if you need the funds back at once.

Rolling `028` back drops the columns and returns every gated hold to the
conservative rule; safe in the direction that matters (it can only hold more
money, never release more).

### Migration `030`: `TEMPORARY` is revoked from `PUBLIC`, and the migration credential must be able to do it

**Landed (Wave 5; invariant I-68; audit `install-roles.md` C1/C2).**

Migration `030` closes the two Critical findings that let a leaked
`ledger_app` credential commit a one-sided journal entry: it pins
`search_path = public, pg_temp` on every function in the schema, rewrites the
balance guard so it keeps no dedup state in `pg_temp`, and -- the part that
can break an install -- runs

    REVOKE TEMPORARY ON DATABASE <the ledger database> FROM PUBLIC;

**What a consumer must do.**

1. **If anything you run against this database creates temporary tables on the
   `ledger_app` or `ledger_ro` credential, it will stop working.** Nothing in
   this repository does after `030` (the balance guard's dedup set was the
   only production `CREATE TEMP` and `030` deletes it), and the privilege is
   what both C1 and C2 needed, so it goes. If you genuinely need it for one
   role, grant it back narrowly -- `GRANT TEMPORARY ON DATABASE <db> TO
   <role>` -- and understand that you are re-opening the vector the pins
   `postgres.TestBalanceGuard_SurvivesPgTempRelationShadowing` and
   `postgres.TestBalanceGuard_DedupSetCannotBePreSeeded` cover. Those two
   deliberately run WITH the privilege granted back, so the guard is proven to
   hold without this layer; it is depth, not the wall.

2. **The migration credential must be the database owner or a superuser**, or
   `030` stops with a named remedy instead of running. Only a database owner
   can revoke a database privilege, and migrations `002+` run as
   `ledger_owner`, which is not it -- `030` drops back to the session user
   (`SET LOCAL ROLE NONE`, restored at COMMIT) to make the attempt. The
   RUNBOOK's main path (bootstrap credential owns the database) satisfies
   this. The one documented shape that does not is "migrate an
   already-installed database using the `ledger_owner` credential itself"; for
   that deployment, have a DBA run the `REVOKE` above once and re-run the
   migration -- `030` treats already-revoked as done, so the second run
   proceeds.

   The failure is loud on purpose. Logging a warning and carrying on would
   leave a database that reports migrated while the privilege behind two
   Critical findings is still granted, which is exactly the "not run reads as
   passed" shape this repo keeps finding.

Rolling `030` back restores `TEMPORARY` to `PUBLIC` (best-effort, with a
`WARNING` if the credential cannot), unpins the ten functions and restores the
`pg_temp`-dedup balance guard -- i.e. it re-opens C1 and C2, which is what
going back to the previous release means.

### Migration `031`: the balance guard aggregates unconditionally, and is measurably slower on very large journals

**Landed (Wave 5 follow-up; invariant I-68; recheck finding N1).**

No API changes and no schema changes a consumer has to adapt to. This entry
exists for the two run-time facts.

**1. Journals with very many entries cost more to post.** Migration `030`
arranged for the per-journal balance aggregate to run once per journal;
`031` removes that arrangement because the caller could move when it ran
(`SET CONSTRAINTS ALL IMMEDIATE`, no privilege required) and thereby skip it
entirely. The aggregate is now unconditional -- once per entry write, O(N²) in
entries per journal. Measured through the real `PostJournal` path, median of
11, ms per journal:

| entries/journal | 2 | 6 | 20 | 100 | 500 | 2000 |
|---|---|---|---|---|---|---|
| `030` | 3.35 | 3.71 | 6.13 | 20.81 | 96.78 | 363.61 |
| `031` | 2.92 | 3.47 | 6.43 | 26.09 | 211.81 | 2268.63 |

**What a consumer must do.** Nothing, if journals have the handful of entries the
presets produce -- at 2--6 entries `031` is marginally *faster*. If you post
journals with hundreds of entries, expect the difference above and size for
it (`docs/CAPACITY.md`). `core` places no cap on entries per journal, so the
curve is yours to stay off.

**2. `SET CONSTRAINTS ... IMMEDIATE` now breaks honest writes instead of
silently disabling the check.** The balance guard is `DEFERRABLE INITIALLY
DEFERRED` because a journal is written one entry per statement: after the
first entry it genuinely does not balance. With the aggregate unconditional, a
transaction that turns deferral off is refused at its first entry.

**What a consumer must do.** Do not issue `SET CONSTRAINTS` on a connection
that posts journals. Nothing in this library does, and there was never a
reason to -- but before `031` doing so quietly turned the guard off, and now
it fails loudly instead. That is the direction to prefer: the knob can make an
honest write fail, never a dishonest one succeed.

Rolling `031` back restores `030`'s journals-level trigger, its helper, the
`ledger_app` EXECUTE grant and the xmin skip -- i.e. it re-opens N1.

---

## 0.6.0 and earlier

Recorded here after the fact: these were tracked in an audit worklist
(`docs/audits/2026-08-25-financial-engineering/TODO.md` §10) rather than in the
release process, which is the practice this file replaces. That file keeps the
full argumentation; the entries below are what a consumer needs.

### `core.Reserver.Release`, `core.Reserver.FinalizeSettlement`, `core.SettleInput`, `core.TransitionInput`

Idempotency keys became mandatory on every reservation and booking state
change. `Release(ctx, reservationUID string)` →
`Release(ctx, core.ReleaseInput)`; `FinalizeSettlement` likewise;
`core.SettleInput.IdempotencyKey` and `core.TransitionInput.IdempotencyKey` are
now required by `Validate()`. HTTP: `POST /reservations/{uid}/settle`,
`/finalize` and `/release` all require `idempotency_key` in the body.

⚠️ Do not derive a transition key as `<booking_uid>-<to_status>`: a lifecycle
may legitimately reach the same status twice (withdrawal `failed → reserved`,
sweep `failed → pending`), and that derivation makes the second, legitimate
retry short-circuit on the first one's receipt. Derive from the source event
occurrence instead.

### `core.CheckpointIntegrityStore.RebuildCheckpoint`

Returns a uid-based `*core.BalanceCheckpoint` (`CurrencyUID` /
`ClassificationUID string`, no `LastEntryID`) instead of the id-based type of
the same name. Read `cp.CurrencyUID` / `cp.ClassificationUID`; for a watermark,
use `RecomputeBalance` or the `checkpoint_rebuilds` audit table. The id-keyed
working types moved to `service.BalanceCheckpoint` / `service.RollupQueueItem`.

### `pkg/httpx.Error`'s HTTP mapping for four `core` sentinels

`core.ErrUnauthorizedJournal`: `500`/`19999` → `422`/`14010`, and retryable
`true` → `false` (that reversal *is* the fix — a tamper rejection was being
dressed up as a transient error). `core.ErrRollupPending` and
`core.ErrAttestorUnavailable`: `500`/`19999` → `503`/`18103`/`18104`. New
sentinel `core.ErrTransient` → `503`/`18105`. Retry logic matching the literal
`19999` for these cases must match the new codes.

### `server.PagedResponse.NextCursor`, `holderTransactionsPage.NextCursor`

`string` with `omitempty` → `*string`. On the wire, an exhausted page changes
from a missing key or `""` to a literal `null`. `!body.next_cursor` still
works; `"next_cursor" in body` or `typeof next_cursor === "string"` does not.

### `GET /holder/transactions` field `kind`

Now `core.HolderTxKind`: a stable product enum — `deposit`, `withdrawal`,
`transfer`, `fee`, `adjustment`, `other` — rather than a journal-type code
(which narrated internal mechanism) or a uid (which differs per deployment).
Untagged journal types read as `other`; the wire never carries `""`. Match the
enum values, and rekey `@azex/ledger-react`'s `kindLabels` prop accordingly.
`kind_label` is unchanged. Library consumers can tag their own journal types
via `core.JournalTypeStore.SetHolderKind`.

### `GET /system/health`, `GET /system/ready` failure bodies

Hand-written `{"status":"degraded","db":"down"}` / `{"status":"starting"}` →
the standard envelope `{"code":18101,"message":{"text":"…"},"data":null}`.
Probe scripts must key on HTTP 503, not on a `status` string in the body.

### `POST /journals` `effective_at`, `POST /bookings/{uid}/transition` `source`

Documented but never read; now honored. A caller that sent junk in these
fields expecting it to be ignored must check it.

### `presets` template directions and shapes

`transfer_out` / `transfer_in` / `fee_charge` debit-credit directions were
corrected — **consumers must reverse existing journals posted with the wrong
direction**. Fractional-reversal aggregation was corrected: check existing
reversals of journals with repeated dimensions.

### Service binary and deployment surface removed

The repository ships no binary. The consumer's own composition root mounts
`server`'s `http.Handler` (see `examples/fullstack`).
