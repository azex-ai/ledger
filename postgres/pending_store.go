package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

// Compile-time interface assertions.
var (
	_ core.PendingBalanceWriter  = (*PendingStore)(nil)
	_ core.PendingTimeoutSweeper = (*PendingStore)(nil)
)

// PendingStore implements PendingBalanceWriter and PendingTimeoutSweeper.
//
// It operates on top of LedgerStore.PostJournal (which handles advisory
// locking, idempotency, and rollup-queue enqueueing) using the well-known
// deposit_pending / deposit_confirm_pending / deposit_release_pending template
// journal types. AddPending/ConfirmPending/CancelPending resolve the
// classification codes each call needs via resolveClassificationIDs, never
// caching them on the store; ExpirePendingOlderThan does the same. See
// NewPendingStore's doc comment for why nothing is resolved (or can fail) at
// construction time -- installing the pending bundle
// (presets.InstallPendingBundle) is required before any of these methods
// succeed, but that surfaces as a core.ErrNotFound from the first call that
// needs a classification the bundle would have created, not from
// construction.
//
// Pool-mode vs tx-mode mirror LedgerStore semantics:
//   - pool mode: each public method starts its own transaction.
//   - tx mode  : obtained via WithDB; callers own the transaction lifecycle.
type PendingStore struct {
	pool       *pgxpool.Pool
	db         DBTX
	q          *sqlcgen.Queries
	ledger     *LedgerStore
	classStore *ClassificationStore
	// verifiedBalance turns ConfirmPending's V term on. Nil means the
	// deployment configured no core.Attestor, so its journals are unsigned
	// and there is nothing a verifier could confirm -- see ConfirmPending
	// and I-64 for what that costs.
	verifiedBalance core.VerifiedBalanceReader
	// metrics receives the sweeper's blocked-dimension gauge
	// (core.Metrics.PendingExpiryBlocked). Never nil: NewPendingStore
	// defaults it to a no-op, WithMetrics replaces it.
	metrics core.Metrics
}

// NewPendingStore constructs a PendingStore. It performs no I/O and cannot
// fail -- classification IDs are resolved per call (resolveClassificationIDs),
// never cached on the store, so there is nothing to resolve or cache here.
// Per-call resolution is also what keeps the store race-free across the
// goroutines it is shared between (caching at construction time would freeze
// in whatever ids happened to exist yet, and never notice a later install).
//
// verifiedBalance is ConfirmPending's authorization term (I-64, contract
// §7.20). Pass the same core.VerifiedBalanceReader ReserverStore's gate uses
// when the deployment has an Attestor, and nil when it does not — see
// ConfirmPending for the two behaviours and I-64's boundary section for what
// the nil case does not defend against.
//
// It is a positional parameter and not a chained WithVerifiedBalance option on
// purpose: an option can be forgotten, and forgetting this one silently
// disables the only check standing between a forged pending entry and
// spendable balance — the exact "未运行 ≠ 通过" shape working-agreements §3
// forbids. Typing nil is a decision a reader can see; an omission is not.
// ReserverStore takes its own reader positionally for the same reason.
func NewPendingStore(pool *pgxpool.Pool, ledger *LedgerStore, classStore *ClassificationStore, verifiedBalance core.VerifiedBalanceReader) *PendingStore {
	return &PendingStore{
		pool:            pool,
		db:              pool,
		q:               sqlcgen.New(pool),
		ledger:          ledger,
		classStore:      classStore,
		verifiedBalance: verifiedBalance,
		metrics:         core.NopMetrics(),
	}
}

// WithDB returns a clone bound to an existing transaction or DBTX.  The caller
// owns tx lifecycle.
//
// verifiedBalance is carried across so the clone can tell "no gate configured"
// from "gate configured but unreachable from here". It is deliberately NOT
// rebound to the transaction: the reader may call a remote AuthVerifier, and
// financial.md forbids that inside an open transaction, so ConfirmPending
// fails closed on a tx-bound clone rather than dialing out with the caller's
// locks held. Same rule, same reason as VerifiedBalanceStore.WithDB.
func (s *PendingStore) WithDB(db DBTX, ledger *LedgerStore, classStore *ClassificationStore) *PendingStore {
	return &PendingStore{
		pool:            nil,
		db:              db,
		q:               sqlcgen.New(db),
		ledger:          ledger,
		classStore:      classStore,
		verifiedBalance: s.verifiedBalance,
		metrics:         s.metrics,
	}
}

// WithMetrics returns a copy of the store that reports to m (nil keeps the
// current collector). The only signal it emits is
// core.Metrics.PendingExpiryBlocked, from ExpirePendingOlderThan.
func (s *PendingStore) WithMetrics(m core.Metrics) *PendingStore {
	out := *s
	if m != nil {
		out.metrics = m
	}
	return &out
}

// AddPending moves funds into the pending classification (two-phase step 1).
// Entry pattern: DR suspense (system), CR pending (user).
// Idempotent on IdempotencyKey.
func (s *PendingStore) AddPending(ctx context.Context, in core.AddPendingInput) (*core.Journal, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	clsIDs, err := s.resolveClassificationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("pending: add: %w", err)
	}

	systemHolder := core.SystemAccountHolder(in.AccountHolder)

	input := core.JournalInput{
		IdempotencyKey: in.IdempotencyKey,
		ActorID:        in.ActorID,
		Source:         in.Source,
		Metadata:       in.Metadata,
		Entries: []core.EntryInput{
			// DR suspense (system) — funds held by platform
			{
				AccountHolder:     systemHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.suspense,
				EntryType:         core.EntryTypeDebit,
				Amount:            in.Amount,
			},
			// CR pending (user) — in-flight deposit credited to user pending
			{
				AccountHolder:     in.AccountHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.pending,
				EntryType:         core.EntryTypeCredit,
				Amount:            in.Amount,
			},
		},
	}

	// Resolve the journal type uid for "deposit_pending"
	jt, err := s.q.GetJournalTypeByCode(ctx, "deposit_pending")
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("pending: add: journal type 'deposit_pending' not found — install pending bundle first: %w", core.ErrNotFound)
		}
		return nil, fmt.Errorf("pending: add: resolve journal type: %w", err)
	}
	input.JournalTypeUID = pgToUID(jt.Uid)

	return s.ledger.PostJournal(ctx, input)
}

// ConfirmPending settles a pending deposit (two-phase step 2 — success path).
// Entry pattern (4 lines):
//
//	DR pending   (user)   — clears user's pending balance
//	DR main_wallet (user) — credits user's spendable balance
//	CR suspense  (system) — clears platform suspense
//	CR custodial (system) — records platform custody gain
//
// Idempotent on IdempotencyKey.
//
// This call mints spendable balance, so what it may move is gated on two
// figures, neither of which reads balance_checkpoints (I-64, contract §7.18 +
// §7.20) — the same pair, for the same reasons, as Reserve's
// RequireVerifiedBalance gate (I-49):
//
//   - V, when the deployment configured a core.Attestor: every journal
//     contributing to the holder's pending dimension must pass a live
//     signature check. One unauthorized contributor refuses the whole confirm
//     with core.ErrUnauthorizedJournal — never "exclude the bad one and use
//     the rest" (I-32's UNDEFINED rule). Computed BEFORE the transaction
//     opens, because a core.AuthVerifier may be a remote call.
//   - E: an entries-only recompute of the same dimension, taken under the
//     (holder, currency) advisory lock in pure SQL.
//
// Returns ErrInsufficientBalance when Amount exceeds min(V, E), or
// ErrUnauthorizedJournal when the V half refuses. With no Attestor configured
// the journals this ledger writes are unsigned, there is nothing a verifier
// could confirm, and the gate is E only — real entries, but unauthenticated
// ones (I-64's boundary section).
//
// Returns ErrInvalidInput when called on a transaction-bound clone while V is
// configured: see the guard below.
func (s *PendingStore) ConfirmPending(ctx context.Context, in core.ConfirmPendingInput) (*core.Journal, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	clsIDs, err := s.resolveClassificationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("pending: confirm: %w", err)
	}

	jt, err := s.q.GetJournalTypeByCode(ctx, "deposit_confirm_pending")
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("pending: confirm: journal type 'deposit_confirm_pending' not found: %w", core.ErrNotFound)
		}
		return nil, fmt.Errorf("pending: confirm: resolve journal type: %w", err)
	}

	input := s.buildConfirmPendingJournalInput(in, clsIDs)
	input.JournalTypeUID = pgToUID(jt.Uid)

	// Fail closed on a tx-bound clone before anything else, including the
	// idempotency short-circuit -- "is this composition supported" must not
	// depend on whether the caller happens to be retrying. s.pool == nil means
	// this store came from WithDB, i.e. we are inside a caller's
	// ledger.Service.RunInTx: a transaction is already open, and the V term
	// needs a possibly-remote core.AuthVerifier, which financial.md forbids
	// from inside one. Degrading to E-only here instead would be the silent
	// downgrade working-agreements §3 exists to prevent -- the same
	// ConfirmPending would be gated or ungated depending on how the consumer
	// happened to compose it. Same guard, same wording, same reason as
	// ReserverStore.Reserve's.
	if s.pool == nil && s.verifiedBalance != nil {
		return nil, fmt.Errorf("pending: confirm: called on a transaction-bound store while the verified-balance gate is configured; the gate may call a remote AuthVerifier and financial.md forbids that inside an open transaction -- call ConfirmPending on the top-level Service BEFORE opening a RunInTx, not from inside its callback: %w", core.ErrInvalidInput)
	}

	// Idempotency check first — avoid acquiring a balance lock if already
	// posted, and avoid the verifier round trip below on a replay (the same
	// saving LedgerStore.Authorize makes before signing).
	existing, err := s.q.GetJournalByIdempotencyKey(ctx, in.IdempotencyKey)
	if err == nil {
		return s.ledger.ensureJournalMatchesInput(ctx, s.q, existing, input)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("pending: confirm: idempotency check: %w", err)
	}

	var verifiedPendingBase *decimal.Decimal
	if s.verifiedBalance != nil {
		verified, err := s.verifiedBalance.VerifiedBalance(ctx, in.AccountHolder, in.CurrencyUID, clsIDs.pending)
		if err != nil {
			return nil, fmt.Errorf("pending: confirm: verified pending balance: %w", err)
		}
		verifiedPendingBase = &verified
	}

	return s.checkPendingBalanceAndPost(ctx, "pending: confirm", in.AccountHolder, in.CurrencyUID, clsIDs.pending, in.Amount, input, verifiedPendingBase, nil)
}

// CancelPending reverses a pending deposit (two-phase step 2 — cancel path).
// Posts a compensating journal: DR pending (user), CR suspense (system).
// The original AddPending journal is never mutated (append-only principle).
// Returns ErrInsufficientBalance if the pending balance is already zero —
// recomputed from journal_entries, on the same basis as ConfirmPending (I-64).
// Idempotent on IdempotencyKey.
func (s *PendingStore) CancelPending(ctx context.Context, in core.CancelPendingInput) (*core.Journal, error) {
	if err := in.Validate(); err != nil {
		return nil, err
	}

	clsIDs, err := s.resolveClassificationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("pending: cancel: %w", err)
	}

	jt, err := s.q.GetJournalTypeByCode(ctx, "deposit_release_pending")
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("pending: cancel: journal type 'deposit_release_pending' not found: %w", core.ErrNotFound)
		}
		return nil, fmt.Errorf("pending: cancel: resolve journal type: %w", err)
	}

	input := s.buildCancelPendingJournalInput(in, clsIDs)
	input.JournalTypeUID = pgToUID(jt.Uid)

	// Idempotency check first — avoid acquiring a balance lock if already posted.
	existing, err := s.q.GetJournalByIdempotencyKey(ctx, in.IdempotencyKey)
	if err == nil {
		return s.ledger.ensureJournalMatchesInput(ctx, s.q, existing, input)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("pending: cancel: idempotency check: %w", err)
	}

	// No V term, deliberately (contract §7.20). Cancelling only ever moves
	// pending back to the system's suspense account -- it creates no spendable
	// balance and signs nothing into an available-role classification, so the
	// laundering ConfirmPending's V term exists to stop has no counterpart
	// here. Verifying would cost a possibly-remote round trip on the timeout
	// sweeper's hot path (ExpirePendingOlderThan cancels up to 1 000 rows a
	// call) to refuse an operation whose worst case is refusing itself. The
	// entries-only E term still applies: a forged checkpoint cannot inflate
	// what may be cancelled.
	return s.checkPendingBalanceAndPost(ctx, "pending: cancel", in.AccountHolder, in.CurrencyUID, clsIDs.pending, in.Amount, input, nil, nil)
}

// checkPendingBalanceAndPost serializes the (holder, currency_id) balance with
// an advisory lock, reads the pending balance under the lock, rejects if
// insufficient, and posts the journal — all in one transaction so two
// concurrent confirms or cancels cannot both pass the balance check (TOCTOU).
//
// In pool mode this method begins and commits its own transaction. In tx mode
// the caller's transaction is used; the caller owns commit/rollback.
//
// verifiedPendingBase is non-nil exactly when ConfirmPending's V term ran; it
// carries the authorized pending figure computed before this transaction
// opened, and the gate below takes the minimum of it and the under-lock
// entries-only recompute. Nil (CancelPending always, ConfirmPending on a
// deployment with no Attestor) leaves the gate at E alone.
//
// underLock, when non-nil, runs right after the balance locks are granted and
// BEFORE the idempotency recheck. It is the timeout sweeper's compare-and-set
// (ExpirePendingOlderThan): the sweeper sized and keyed its release from an
// unlocked read, and underLock re-reads the dimension under the lock and
// returns errPendingExpiryStateMoved when anything was posted to it in
// between. It runs before the recheck because the sweeper's key embeds the
// state it was computed from, so finding that key already posted is itself
// proof that the state moved -- reaching the recheck would only turn a stale
// read into an ErrConflict.
//
// Signing: in pool mode this method owns its own transaction the same way
// LedgerStore.PostJournal's pool-mode branch does, so it follows the same
// rule (financial.md: no external call inside an open transaction) —
// Authorize runs strictly before Begin, and the resulting AuthorizedJournal
// is posted via PostAuthorized once inside the transaction, instead of
// calling PostJournal on a WithDB-bound LedgerStore (which would always
// produce AuthStatusUnsignedTxMode, indistinguishable from "no Attestor
// configured", regardless of pool mode — see PostJournal's own doc comment).
// Before this, ConfirmPending/CancelPending journals were unsigned even when
// this Service was constructed WithAttestor, because this method's own
// transaction made the inner LedgerStore look tx-bound by the time
// PostJournal ran. In tx mode (this PendingStore obtained via WithDB, i.e.
// composed inside ledger.Service.RunInTx) there remains no safe point to
// call the Attestor, so the journal is posted via the plain PostJournal path
// and keeps AuthStatusUnsignedTxMode, exactly like every other write
// composed that way (see ledger.go's RunInTx doc comment).
func (s *PendingStore) checkPendingBalanceAndPost(
	ctx context.Context,
	errPrefix string,
	holder int64,
	currencyUID, pendingClsUID string,
	required decimal.Decimal,
	input core.JournalInput,
	verifiedPendingBase *decimal.Decimal,
	underLock func(qtx *sqlcgen.Queries, currencyID int64) error,
) (*core.Journal, error) {
	run := func(qtx *sqlcgen.Queries, ledger *LedgerStore, authorized *core.AuthorizedJournal) (*core.Journal, error) {
		cur, err := ledger.dims.currencyByUIDOrErr(ctx, qtx, currencyUID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
		// Pre-lock the COMPLETE set of (holder, currency_id) pairs this
		// journal will touch, in the same global order postJournalWithQueries
		// derives (concurrency.md 2026-09-02 Major). Locking only the user's
		// own pair here used to invert the order for the rest of the
		// transaction: PostJournal below takes the system counterpart -holder
		// FIRST (it sorts ascending and SystemAccountHolder(h) = -h is
		// negative), so this path held H and asked for -H while every other
		// write path in the repository holds -H and asks for H. Two entirely
		// ordinary calls -- an AddPending and a ConfirmPending on the same
		// user -- were then enough to close an ABBA cycle on the deposit
		// money-path (SQLSTATE 40P01, retryable but a real failure + latency
		// spike, no malicious input needed).
		//
		// Advisory xact locks are re-entrant, so PostJournal re-taking these
		// same locks a few lines down is a no-op. The user's pair stays in the
		// set, so the TOCTOU protection the pending-balance gate below relies
		// on is unchanged -- asserted rather than assumed, right after.
		resolved, err := ledger.resolveEntries(ctx, qtx, input.Entries)
		if err != nil {
			return nil, fmt.Errorf("%s: resolve entries for lock order: %w", errPrefix, err)
		}
		pairs := balancePairsFromEntries(resolved)
		gatePair := balancePair{holder: holder, currencyID: cur.ID}
		if !slices.Contains(pairs, gatePair) {
			return nil, fmt.Errorf(
				"%s: internal: journal entries do not touch (holder %d, currency %s), so the pending-balance check below would read an unlocked balance: %w",
				errPrefix, holder, currencyUID, core.ErrInvalidInput,
			)
		}
		// Idempotency BEFORE balance, the same order postJournalWithQueries
		// and Reserve use. Taking it here rather than leaving it to
		// PostJournal below (where it would land after these balance locks)
		// is the second half of the same lock-order rule: a concurrent
		// single-journal retry of this key would otherwise hold idem:K while
		// waiting for a balance lock held here. Re-entrant, so PostJournal
		// re-taking it costs nothing.
		if err := acquireIdempotencyLock(ctx, qtx, input.IdempotencyKey); err != nil {
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
		if err := acquireBalanceLocks(ctx, qtx, pairs); err != nil {
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
		if underLock != nil {
			if err := underLock(qtx, cur.ID); err != nil {
				return nil, fmt.Errorf("%s: %w", errPrefix, err)
			}
		}
		// Idempotency recheck UNDER the balance lock (I-3): the caller's
		// pre-check ran before the lock, so a retry racing its original
		// request can pass the pre-check, then arrive here after the original
		// committed and consumed the pending balance. Without this recheck it
		// would hit the balance gate below and get ErrInsufficientBalance
		// instead of the idempotent original journal — a contract violation
		// that misleads callers into treating a completed confirm as failed.
		if existing, err := qtx.GetJournalByIdempotencyKey(ctx, input.IdempotencyKey); err == nil {
			return ledger.ensureJournalMatchesInput(ctx, qtx, existing, input)
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%s: idempotency recheck: %w", errPrefix, err)
		}
		// The amount this gate authorizes is summed from journal_entries
		// alone (I-64). It used to be ledger.GetBalance -- checkpoint +
		// delta -- and balance_checkpoints is the one balance-bearing table
		// that must stay UPDATE-able for the rollup worker, so it carries no
		// append-only trigger and the standing threat model's first row (an
		// attacker holding ledger_app's credential) raises a row in it with
		// one statement. Measured: a forged pending checkpoint of 1,000,000
		// let ConfirmPending move a pending balance that did not exist into
		// main_wallet, on a journal this store then signed with the real
		// Attestor -- which made the forgery indistinguishable from a genuine
		// deposit to BOTH terms of the withdrawal gate (I-49: E sums it
		// because it is a real entry, V accepts it because the signature is
		// real). See docs/audits/2026-09-02-deep-audit/w3-review/money-path.md
		// M-1's sibling and contract §7.18.
		//
		// Same query I-49's E term uses, for the same reason and in the same
		// place: pure SQL, on this transaction, under the (holder, currency)
		// advisory lock taken above -- so it is current (a concurrent drain
		// that commits before the lock is released is visible) and makes no
		// external call while the transaction is open (financial.md).
		bal, err := pendingBalanceFromEntries(ctx, qtx, ledger.dims, holder, cur.ID, pendingClsUID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
		// When the V term ran (ConfirmPending with an Attestor configured),
		// the gate is min(V, E) -- I-49's rule, for I-49's reasons, and each
		// figure covers exactly what the other cannot see:
		//
		//   V was authorized, but before this transaction opened, because a
		//     core.AuthVerifier may be remote. It is therefore a fact about a
		//     moment now past.
		//   E is current -- it sees anything that committed before this
		//     lock was granted -- but the sum is pure SQL with no external
		//     call, so it cannot tell a genuine journal from a forged one.
		//
		// Taking the minimum is safe in both directions. A genuine AddPending
		// committing in that window leaves V stale-LOW, and the confirm is
		// refused (retryable; the honest AddPending-then-ConfirmPending
		// sequence never hits it, because the add is committed before the
		// gate runs). A forged, unsigned credit committing in that same
		// window raises E -- V did not see it, V < E, and V wins, so the
		// forgery buys nothing. Using E alone here would leave exactly that
		// race open: verify, then let an unverified number decide the amount.
		if verifiedPendingBase != nil {
			bal = decimal.Min(*verifiedPendingBase, bal)
		}
		if bal.LessThan(required) {
			return nil, fmt.Errorf(
				"%s: insufficient pending balance: available=%s required=%s: %w",
				errPrefix, bal, required, core.ErrInsufficientBalance,
			)
		}
		if authorized != nil {
			return ledger.PostAuthorized(ctx, *authorized)
		}
		return ledger.PostJournal(ctx, input)
	}

	if s.pool == nil {
		// Tx mode: caller owns tx; queries and ledger are already bound to
		// it, and the Attestor cannot be called from inside an
		// already-open transaction. No authorized journal to hand in.
		return run(s.q, s.ledger, nil)
	}

	// Pool mode: sign strictly before opening the transaction below (same
	// placement rule PostJournal's own pool-mode branch follows). Authorize
	// itself re-checks idempotency before signing (skips signing -- and any
	// Attestor call -- if this key was already posted), so a retried
	// ConfirmPending/CancelPending does not needlessly re-sign.
	authorized, err := s.ledger.Authorize(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("%s: authorize: %w", errPrefix, err)
	}

	tx, err := beginReadCommitted(ctx, s.pool)
	if err != nil {
		return nil, fmt.Errorf("%s: begin: %w", errPrefix, err)
	}
	defer tx.Rollback(ctx)

	j, err := run(s.q.WithTx(tx), s.ledger.WithDB(tx), &authorized)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("%s: commit: %w", errPrefix, err)
	}
	return j, nil
}

// pendingBalanceFromEntries sums every journal_entries row for the
// (holder, currency, pending-classification) dimension from the beginning of
// history. balance_checkpoints is referenced nowhere in it -- that is the
// whole point (I-64).
//
// It is deliberately the same generated query CheckpointIntegrityStore.
// RecomputeBalance and ReserverStore.sumAvailableFromEntriesWithQueries run
// (RecomputeCheckpointFromEntries), rather than a second hand-written sum: the
// signed-amount convention lives in one SQL function (ledger_signed_amount,
// I-50) reached through one query, so "entries-only recompute" cannot come to
// mean two slightly different things in two gates.
//
// It takes the caller's *sqlcgen.Queries rather than a store handle because
// its one caller runs inside an open transaction whose advisory locks are
// already held; going through a pool-bound store there would read a different
// snapshot on a different connection and silently drop the lock's protection.
//
// The classification is resolved through the same dimCache the surrounding
// transaction uses (uid -> internal id; internal ids never cross back into
// core types, api-contract §3).
func pendingBalanceFromEntries(
	ctx context.Context,
	q *sqlcgen.Queries,
	dims *dimCache,
	holder, currencyID int64,
	pendingClsUID string,
) (decimal.Decimal, error) {
	cls, err := dims.classByUIDOrErr(ctx, q, pendingClsUID)
	if err != nil {
		return decimal.Zero, fmt.Errorf("recompute pending balance from entries: %w", err)
	}
	row, err := q.RecomputeCheckpointFromEntries(ctx, sqlcgen.RecomputeCheckpointFromEntriesParams{
		AccountHolder:    holder,
		CurrencyID:       currencyID,
		ClassificationID: cls.ID,
	})
	if err != nil {
		return decimal.Zero, fmt.Errorf("recompute pending balance from entries: %w", err)
	}
	balance, err := numericToDecimal(row.Balance)
	if err != nil {
		return decimal.Zero, fmt.Errorf("recompute pending balance from entries: convert: %w", err)
	}
	return balance, nil
}

func (s *PendingStore) buildConfirmPendingJournalInput(in core.ConfirmPendingInput, clsIDs pendingClassIDs) core.JournalInput {
	systemHolder := core.SystemAccountHolder(in.AccountHolder)
	return core.JournalInput{
		IdempotencyKey: in.IdempotencyKey,
		ActorID:        in.ActorID,
		Source:         in.Source,
		Metadata:       in.Metadata,
		Entries: []core.EntryInput{
			{
				AccountHolder:     in.AccountHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.pending,
				EntryType:         core.EntryTypeDebit,
				Amount:            in.Amount,
			},
			{
				AccountHolder:     in.AccountHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.mainWallet,
				EntryType:         core.EntryTypeDebit,
				Amount:            in.Amount,
			},
			{
				AccountHolder:     systemHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.suspense,
				EntryType:         core.EntryTypeCredit,
				Amount:            in.Amount,
			},
			{
				AccountHolder:     systemHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.custodial,
				EntryType:         core.EntryTypeCredit,
				Amount:            in.Amount,
			},
		},
	}
}

func (s *PendingStore) buildCancelPendingJournalInput(in core.CancelPendingInput, clsIDs pendingClassIDs) core.JournalInput {
	reason := in.Reason
	if reason == "" {
		reason = "cancelled"
	}

	meta := make(map[string]string, len(in.Metadata)+1)
	for k, v := range in.Metadata {
		meta[k] = v
	}
	meta["reason"] = reason

	systemHolder := core.SystemAccountHolder(in.AccountHolder)
	return core.JournalInput{
		IdempotencyKey: in.IdempotencyKey,
		ActorID:        in.ActorID,
		Source:         in.Source,
		Metadata:       meta,
		Entries: []core.EntryInput{
			{
				AccountHolder:     in.AccountHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.pending,
				EntryType:         core.EntryTypeDebit,
				Amount:            in.Amount,
			},
			{
				AccountHolder:     systemHolder,
				CurrencyUID:       in.CurrencyUID,
				ClassificationUID: clsIDs.suspense,
				EntryType:         core.EntryTypeCredit,
				Amount:            in.Amount,
			},
		},
	}
}

// errPendingExpiryStateMoved is the timeout sweeper's "stand down" signal:
// an entry was posted to the dimension between the unlocked read that sized
// the release and the locked re-read. Not an error to the caller -- the next
// sweep re-reads and acts on the new state.
var errPendingExpiryStateMoved = errors.New("pending dimension changed since it was read")

// ExpirePendingOlderThan releases pending money that has outlived
// [threshold], by posting compensating deposit_release_pending journals.
//
// What is released per (holder, currency) is its STALE pending amount: the
// pending balance minus everything journals created within [threshold] added
// to it. Pending balances are fungible per dimension -- ConfirmPending and
// CancelPending name an amount, not a deposit -- so the sweeper attributes
// every drain to the oldest pending credit first. A deposit still inside its
// validity window is therefore never released, however earlier drains were
// really meant (F7, 2026-12-21 race audit: the sweeper used to pick the
// oldest deposit_pending journal of the dimension, settled or not, and
// release min(its amount, the aggregate balance) -- i.e. fresh deposits).
//
// The price is liveness, and it is not bounded (review-deposit R-2, I-72):
// if a drain was in fact meant for a newer deposit, the older one is released
// only once a whole [threshold] passes in which the dimension receives no
// new pending credit. A deposit that never confirms, on a dimension whose
// holder keeps depositing and confirming within [threshold], is therefore
// NEVER released -- the newer deposits' confirmations are charged to it while
// they themselves stay protected. Such dimensions are counted on every call
// (core.Metrics.PendingExpiryBlocked) and listed by ListPendingExpiryBlocked;
// releasing them is an operator's CancelPending (RUNBOOK "Pending timeout
// sweeper"). Fixing it for good needs confirms and cancels that name the
// deposit they settle, which they do not.
//
// Each release is keyed by the exact dimension state it drained (holder,
// currency, newest entry id), and that state is re-read under the balance
// lock before posting. If anything moved, that attempt posts nothing and the
// dimension is re-read, up to pendingExpiryAttempts times, before it is left
// for the next call. Two
// sweepers racing over one dimension therefore post one release
// between them, and a dimension swept once is swept again when more of its
// pending money goes stale -- the previous key, derived from the oldest
// deposit_pending journal, never changed and replayed (or conflicted) on
// every later sweep of the same dimension, forever.
//
// At most 1 000 dimensions are processed per call; only dimensions with
// stale money are listed, so the caller (cron / worker) can call this until 0
// is returned.
//
// Returns the count of releases posted, and any partial error (errors from
// individual dimensions are aggregated, not fatal -- the sweeper is
// idempotent on retry).
func (s *PendingStore) ExpirePendingOlderThan(ctx context.Context, threshold time.Duration) (int, error) {
	clsIDs, err := s.resolveClassificationIDs(ctx)
	if err != nil {
		return 0, fmt.Errorf("pending: expire: %w", err)
	}

	// The database's clock, not this process's: journals.created_at is
	// stamped by the database, and a skewed application clock moved the
	// boundary by the skew (review-deposit R-6). One value for the whole call.
	cutoff, err := s.q.PendingExpiryCutoff(ctx, threshold.Microseconds())
	if err != nil {
		return 0, fmt.Errorf("pending: expire: read cutoff: %w", err)
	}

	pendingCls, err := s.ledger.dims.classByUIDOrErr(ctx, s.q, clsIDs.pending)
	if err != nil {
		return 0, fmt.Errorf("pending: expire: %w", err)
	}
	jt, err := s.q.GetJournalTypeByCode(ctx, "deposit_release_pending")
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, fmt.Errorf("pending: expire: journal type 'deposit_release_pending' not found: %w", core.ErrNotFound)
		}
		return 0, fmt.Errorf("pending: expire: resolve journal type: %w", err)
	}
	rows, err := s.q.ListPendingExpiryCandidates(ctx, sqlcgen.ListPendingExpiryCandidatesParams{
		PendingClassificationID: pendingCls.ID,
		Cutoff:                  cutoff,
	})
	if err != nil {
		return 0, fmt.Errorf("pending: expire: list stale dimensions: %w", err)
	}

	var cancelled int
	var errs []error

	for _, row := range rows {
		rowCur, err := s.ledger.dims.currencyByIDOrErr(ctx, s.q, row.CurrencyID)
		if err != nil {
			errs = append(errs, fmt.Errorf("holder=%d resolve currency: %w", row.AccountHolder, err))
			continue
		}
		posted, err := s.expireDimension(ctx, row.AccountHolder, rowCur, pendingCls.ID, cutoff, clsIDs, pgToUID(jt.Uid))
		if err != nil {
			errs = append(errs, fmt.Errorf(
				"pending: expire: holder=%d currency=%s: %w",
				row.AccountHolder, rowCur.UID, err,
			))
			continue
		}
		if posted {
			cancelled++
		}
	}

	// The blind spot, sampled every call (R-2): dimensions holding pending
	// money older than the cutoff that the sweeper cannot release. A failed
	// sample is reported like any other partial error -- a gauge that
	// silently stops updating would read as "nothing blocked".
	blocked, err := s.q.ListPendingExpiryBlocked(ctx, sqlcgen.ListPendingExpiryBlockedParams{
		PendingClassificationID: pendingCls.ID,
		Cutoff:                  cutoff,
	})
	if err != nil {
		errs = append(errs, fmt.Errorf("pending: expire: count blocked dimensions: %w", err))
	} else {
		s.metrics.PendingExpiryBlocked(int64(len(blocked)))
	}

	if len(errs) > 0 {
		// errors.Join, not %v: this is PendingTimeoutSweeper's ONLY return
		// surface, and a consumer's worker decides retry-vs-alert on it with
		// errors.Is / core.IsRetryable. %v flattens every wrapped sentinel to
		// text, so a transient DB failure and a frozen account came back
		// indistinguishable (consumer-surface.md 2026-09-02 m-13). Join keeps
		// errors.Is reaching through to every sub-error at once.
		return cancelled, fmt.Errorf("pending: expire: %d errors: %w", len(errs), errors.Join(errs...))
	}
	return cancelled, nil
}

// ListPendingExpiryBlocked lists the (holder, currency) pending dimensions
// the timeout sweeper cannot release although they held pending money older
// than [threshold] -- the dimensions core.Metrics.PendingExpiryBlocked
// counts (I-72's liveness limit, review-deposit R-2). At most 1000, ordered
// by holder then currency. Read-only; summed from journal_entries (I-64).
//
// It is a method of the store, not of core.PendingTimeoutSweeper, so adding
// it breaks no implementer of that interface; ledger-cli's
// `pending blocked` is its operator surface.
func (s *PendingStore) ListPendingExpiryBlocked(ctx context.Context, threshold time.Duration) ([]core.PendingExpiryBlocked, error) {
	clsIDs, err := s.resolveClassificationIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("pending: list blocked: %w", err)
	}
	pendingCls, err := s.ledger.dims.classByUIDOrErr(ctx, s.q, clsIDs.pending)
	if err != nil {
		return nil, fmt.Errorf("pending: list blocked: %w", err)
	}
	cutoff, err := s.q.PendingExpiryCutoff(ctx, threshold.Microseconds())
	if err != nil {
		return nil, fmt.Errorf("pending: list blocked: read cutoff: %w", err)
	}
	rows, err := s.q.ListPendingExpiryBlocked(ctx, sqlcgen.ListPendingExpiryBlockedParams{
		PendingClassificationID: pendingCls.ID,
		Cutoff:                  cutoff,
	})
	if err != nil {
		return nil, fmt.Errorf("pending: list blocked: %w", err)
	}
	out := make([]core.PendingExpiryBlocked, 0, len(rows))
	for _, row := range rows {
		cur, err := s.ledger.dims.currencyByIDOrErr(ctx, s.q, row.CurrencyID)
		if err != nil {
			return nil, fmt.Errorf("pending: list blocked: holder=%d resolve currency: %w", row.AccountHolder, err)
		}
		balance, err := numericToDecimal(row.Balance)
		if err != nil {
			return nil, fmt.Errorf("pending: list blocked: balance: %w", err)
		}
		held, err := numericToDecimal(row.HeldAtCutoff)
		if err != nil {
			return nil, fmt.Errorf("pending: list blocked: held at cutoff: %w", err)
		}
		out = append(out, core.PendingExpiryBlocked{
			AccountHolder: row.AccountHolder,
			CurrencyUID:   cur.UID,
			Balance:       balance,
			HeldAtCutoff:  held,
		})
	}
	return out, nil
}

// pendingExpiryState is one dimension's GetPendingExpiryState row, decoded.
type pendingExpiryState struct {
	stale       decimal.Decimal
	lastEntryID int64
}

func readPendingExpiryState(ctx context.Context, q *sqlcgen.Queries, holder, currencyID, pendingClsID int64, cutoff time.Time) (pendingExpiryState, error) {
	row, err := q.GetPendingExpiryState(ctx, sqlcgen.GetPendingExpiryStateParams{
		AccountHolder:           holder,
		CurrencyID:              currencyID,
		PendingClassificationID: pendingClsID,
		Cutoff:                  cutoff,
	})
	if err != nil {
		return pendingExpiryState{}, fmt.Errorf("read pending expiry state: %w", err)
	}
	balance, err := numericToDecimal(row.Balance)
	if err != nil {
		return pendingExpiryState{}, fmt.Errorf("read pending expiry state: balance: %w", err)
	}
	fresh, err := numericToDecimal(row.FreshIncrease)
	if err != nil {
		return pendingExpiryState{}, fmt.Errorf("read pending expiry state: fresh increase: %w", err)
	}
	return pendingExpiryState{stale: balance.Sub(fresh), lastEntryID: row.LastEntryID}, nil
}

// pendingExpiryAttempts bounds how often expireDimension re-reads a
// dimension that moved between its unlocked read and the locked re-check
// (review-deposit R-5). One write in that window used to skip the dimension
// for the whole call; a few immediate retries absorb ordinary traffic, and
// the bound keeps a dimension written continuously from holding the sweep.
const pendingExpiryAttempts = 3

// expireDimension releases one dimension's stale pending amount, or does
// nothing. posted reports whether a release journal was written by THIS
// call; a dimension that turned out to have nothing stale, or that kept
// moving under the lock for pendingExpiryAttempts tries, returns
// (false, nil).
func (s *PendingStore) expireDimension(
	ctx context.Context,
	holder int64,
	cur dimCurrency,
	pendingClsID int64,
	cutoff time.Time,
	clsIDs pendingClassIDs,
	journalTypeUID string,
) (bool, error) {
	for range pendingExpiryAttempts {
		posted, err := s.expireDimensionOnce(ctx, holder, cur, pendingClsID, cutoff, clsIDs, journalTypeUID)
		if errors.Is(err, errPendingExpiryStateMoved) {
			continue
		}
		return posted, err
	}
	return false, nil
}

// expireDimensionOnce is one read-size-lock-recheck-post attempt.
// errPendingExpiryStateMoved means the dimension moved under the lock.
func (s *PendingStore) expireDimensionOnce(
	ctx context.Context,
	holder int64,
	cur dimCurrency,
	pendingClsID int64,
	cutoff time.Time,
	clsIDs pendingClassIDs,
	journalTypeUID string,
) (bool, error) {
	currencyUID := cur.UID
	seen, err := readPendingExpiryState(ctx, s.q, holder, cur.ID, pendingClsID, cutoff)
	if err != nil {
		return false, err
	}
	if !seen.stale.IsPositive() {
		return false, nil
	}

	input := s.buildCancelPendingJournalInput(core.CancelPendingInput{
		AccountHolder: holder,
		CurrencyUID:   currencyUID,
		Amount:        seen.stale,
		Reason:        "expired",
		IdempotencyKey: fmt.Sprintf(core.IdempotencyPrefixPendingExpire+"holder=%d:currency=%s:through_entry=%d",
			holder, currencyUID, seen.lastEntryID),
		Source: "pending_timeout_sweeper",
	}, clsIDs)
	input.JournalTypeUID = journalTypeUID

	underLock := func(qtx *sqlcgen.Queries, currencyID int64) error {
		now, err := readPendingExpiryState(ctx, qtx, holder, currencyID, pendingClsID, cutoff)
		if err != nil {
			return err
		}
		if now.lastEntryID != seen.lastEntryID || !now.stale.Equal(seen.stale) {
			return errPendingExpiryStateMoved
		}
		return nil
	}

	// No pre-lock idempotency short-circuit, unlike CancelPending: the key
	// names a state, and a key already posted means that state is gone --
	// underLock detects it (the posted release moved last_entry_id) and the
	// call stands down instead of replaying a release it did not make.
	_, err = s.checkPendingBalanceAndPost(ctx, "pending: expire", holder, currencyUID, clsIDs.pending, seen.stale, input, nil, underLock)
	if err != nil {
		return false, err
	}
	return true, nil
}

// pendingClassIDs holds the resolved classification IDs needed for entry construction.
type pendingClassIDs struct {
	pending    string
	suspense   string
	mainWallet string
	custodial  string
}

// resolveClassificationIDs loads all four required classification IDs.
// Results are cached on the store after first resolution.
func (s *PendingStore) resolveClassificationIDs(ctx context.Context) (pendingClassIDs, error) {
	resolve := func(code string) (string, error) {
		cls, err := s.classStore.GetByCode(ctx, code)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return "", fmt.Errorf("classification %q not found — install pending bundle first: %w", code, core.ErrNotFound)
			}
			return "", fmt.Errorf("get classification %q: %w", code, err)
		}
		return cls.UID, nil
	}

	pendingID, err := resolve("pending")
	if err != nil {
		return pendingClassIDs{}, err
	}
	suspenseID, err := resolve("suspense")
	if err != nil {
		return pendingClassIDs{}, err
	}
	mainWalletID, err := resolve("main_wallet")
	if err != nil {
		return pendingClassIDs{}, err
	}
	custodialID, err := resolve("custodial")
	if err != nil {
		return pendingClassIDs{}, err
	}

	return pendingClassIDs{
		pending:    pendingID,
		suspense:   suspenseID,
		mainWallet: mainWalletID,
		custodial:  custodialID,
	}, nil
}
