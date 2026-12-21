// Package service: onchain.go
//
// Onchain orchestrates the crypto deposit + sweep bundle
// (docs/plans/2026-07-11-crypto-deposit-sweep-design.md): deriving and
// registering CREATE2 deposit addresses, ingesting deposit sightings from
// both the pull watcher (chains/evm) and the push webhook
// (channel/onchain), advancing deposit bookings through their confirmation
// lifecycle, detecting reorgs, and periodically sweeping registered
// addresses into the factory's treasury. Like the rest of service/, this
// file only sees core ports -- RPC, signing, and event-log parsing live in
// the chains/evm adapter module.
package service

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"golang.org/x/sync/errgroup"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/presets"
)

// --- consumer-side ports (defined here, implemented elsewhere) ---

// TxComposer atomically composes a booking transition with a journal
// template execution, so a deposit's confirmed-transition and its
// deposit_confirm journal commit or roll back together and cross-link via
// EventUID (mirrors examples/crypto-deposit's manual svc.RunInTx flow).
// service/ cannot depend on the root `ledger` package (ledger.go imports
// service -- a reverse dependency would cycle), so the composition root
// (ledger.go) implements this by closing over (*ledger.Service).RunInTx.
type TxComposer interface {
	RunInTx(ctx context.Context, fn func(ctx context.Context, booker core.Booker, journals core.JournalWriter) error) error
	// AuthorizeTemplate renders templateCode with params into a
	// core.JournalInput and, if a core.Attestor is configured, signs it --
	// entirely outside any transaction (design doc §7.5). Call it BEFORE
	// RunInTx opens, then pass the result into the RunInTx callback's
	// core.JournalWriter.PostAuthorized instead of ExecuteTemplate. This
	// is what closes the gap where a journal composed via RunInTx always
	// posted unsigned, regardless of whether an Attestor was configured --
	// P5's headline use case (M5: forged deposit accounting) is exactly a
	// RunInTx-composed journal (postDepositConfirmedJournal below).
	AuthorizeTemplate(ctx context.Context, templateCode string, params core.TemplateParams) (core.AuthorizedJournal, error)
}

// DeadLetterRecorder persists -- and hands back -- the deposit sightings the
// ingestion path refused to book and the forward scan then moved past
// (design doc §6: a CreateBooking ErrConflict is a normalization bug signal,
// not a transient error -- these must never be silently dropped or endlessly
// retried). Implemented by postgres.IngestDeadLetterStore.
//
// The read half exists because writing the row was never the whole
// requirement (C-2, docs/audits/2026-09-03-independent-review/onchain-ops.md):
// design doc §140 asks for "alert plus a dead-letter table a human works",
// and until this interface could be read from, the table had no metric, no
// operator surface and no way back into the ledger for a deposit that a
// configuration fix had since made bookable.
type DeadLetterRecorder interface {
	RecordDeadLetter(ctx context.Context, sighting core.DepositSighting, idempotencyKey, reason string) error
	// ListDeadLetters returns a page of dead letters, newest first, plus the
	// opaque cursor for the next (older) page ("" when exhausted).
	ListDeadLetters(ctx context.Context, cursor string, limit int32) (letters []core.IngestDeadLetter, nextCursor string, err error)
	// GetDeadLetter returns one dead letter by uid, including the sighting
	// recorded on it -- what ReplayDeadLetter re-drives.
	GetDeadLetter(ctx context.Context, uid string) (core.IngestDeadLetter, error)
	// CountUnbookedDeadLetters returns how many dead letters still have no
	// booking, and when the oldest of those was recorded (zero time when
	// there are none) -- the sample behind core.Metrics.DeadLetterBacklog.
	CountUnbookedDeadLetters(ctx context.Context) (count int64, oldest time.Time, err error)
}

// ReorgRecorder persists deposit chain anomalies -- a confirmed deposit
// whose transaction left the canonical chain, and a deposit this watcher
// failed because its transaction disappeared before reaching the
// confirmation threshold (core.ReorgKind*). Implemented by
// postgres.DepositReorgStore.
//
// Both facts used to live only in a log line plus a metrics counter, and the
// recheck that produced them went quiet as soon as the booking's block fell
// outside reorgRecheckWindow -- roughly 17 minutes on a 2-second chain, so
// the answer to "which booking" expired before an on-call engineer could act
// on it (G-M8 / G-M1). An anomaly row outlives the window, the process and
// the log retention period, and only an operator's explicit resolution takes
// it off the queue.
type ReorgRecorder interface {
	// RecordReorg records a detection: it opens the anomaly's first
	// episode, or bumps an open one's last-seen timestamp. Idempotent per
	// (kind, bookingUID) while open. After a close-out with nothing open it
	// writes nothing -- reopening is RecordReorgObservation's call, on what
	// was observed (I-63).
	RecordReorg(ctx context.Context, kind, bookingUID string, chainID int64, txHash, journalUID string) error
	// RecordReorgObservation records whether an anomaly's transaction was
	// just observed on the canonical chain. On an open episode only a change
	// of that conclusion is written: it moves the row's state version, which
	// is what an operator's close-out is compared against, so a recheck that
	// saw the opposite of what the operator decided on refuses the close-out,
	// while one that saw the same thing again does not (F5 / review-deposit
	// R-1). With no open episode, an observation that contradicts the
	// conclusion the latest close-out was decided on opens a new episode;
	// the same conclusion again, or a booking with no anomaly history,
	// writes nothing (review-deposit R-3).
	RecordReorgObservation(ctx context.Context, kind, bookingUID string, txIncluded bool) error
	// ListOpenReorgs returns the oldest unresolved anomalies.
	ListOpenReorgs(ctx context.Context, limit int32) ([]core.DepositReorg, error)
}

// currencyResolver resolves a currency code (e.g. "USDT") to its uid,
// caching the result. core.CurrencyStore has no GetByCode -- this mirrors
// the list-then-match pattern examples/crypto-deposit uses inline.
type currencyResolver struct {
	mu    sync.RWMutex
	byUID map[string]string // code -> uid
}

func newCurrencyResolver() *currencyResolver {
	return &currencyResolver{byUID: make(map[string]string)}
}

func (r *currencyResolver) resolve(ctx context.Context, currencies core.CurrencyStore, code string) (string, error) {
	r.mu.RLock()
	uid, ok := r.byUID[code]
	r.mu.RUnlock()
	if ok {
		return uid, nil
	}

	list, err := currencies.ListCurrencies(ctx, false)
	if err != nil {
		return "", fmt.Errorf("service: onchain: list currencies: %w", err)
	}
	r.mu.Lock()
	for _, c := range list {
		r.byUID[c.Code] = c.UID
	}
	uid, ok = r.byUID[code]
	r.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("service: onchain: currency code %q not registered: %w", code, core.ErrNotFound)
	}
	return uid, nil
}

// classResolver resolves a classification code to its uid, caching the
// result (classifications never change uid once created).
type classResolver struct {
	mu    sync.RWMutex
	byUID map[string]string // code -> uid
}

func newClassResolver() *classResolver {
	return &classResolver{byUID: make(map[string]string)}
}

func (r *classResolver) resolve(ctx context.Context, classifications core.ClassificationStore, code string) (string, error) {
	r.mu.RLock()
	uid, ok := r.byUID[code]
	r.mu.RUnlock()
	if ok {
		return uid, nil
	}

	class, err := classifications.GetByCode(ctx, code)
	if err != nil {
		return "", fmt.Errorf("service: onchain: resolve classification %q: %w", code, err)
	}
	r.mu.Lock()
	r.byUID[code] = class.UID
	r.mu.Unlock()
	return class.UID, nil
}

// Channel/source/template constants for the onchain subsystem. The
// classification codes themselves are presets.DepositClassificationCode /
// presets.SweepClassificationCode (presets only depends on core, so
// importing it here does not cycle) -- keeping one source of truth avoids
// the two ever drifting apart.
const (
	depositConfirmTemplate = "deposit_confirm"
	onchainChannelName     = "onchain"
	onchainSource          = "onchain"
)

// sweepSystemHolderBase offsets the per-chain sweep system holder well
// outside the realistic range of SystemAccountHolder(userID) negations, so a
// sweep booking's AccountHolder can never collide with a real user's system
// mirror account. Sweep bookings never post a journal (presets.SweepLifecycle
// doc comment), so this value never enters the accounting equation -- it
// exists purely so CreateBooking has a non-zero AccountHolder to key on.
const sweepSystemHolderBase = int64(9_000_000_000_000)

// sweepSystemHolder returns the sentinel AccountHolder used for every sweep
// booking on chainID. Distinct per chain so ledger-cli / audit tooling can
// tell sweep batches on different chains apart.
func sweepSystemHolder(chainID int64) int64 {
	return -(sweepSystemHolderBase + chainID)
}

// OnchainDeps bundles every dependency Onchain needs. Required fields are
// validated at Run() time (not at construction, since NewOnchain returns no
// error) -- calling EnsureDepositAddress/IngestDeposit directly with missing
// deps fails fast with a wrapped core.ErrInvalidInput instead of panicking.
type OnchainDeps struct {
	Registry      core.AddressRegistry
	Cursors       core.ChainCursorStore
	Booker        core.Booker
	BookingReader core.BookingReader
	Journals      core.JournalWriter // used directly only for standalone ReverseJournal (deep-reorg auto-reverse); the confirm path goes through TxComposer
	TxComposer    TxComposer
	Reader        core.ChainReader  // nil: watcher/recheck/reorg loops are skipped
	Scanner       core.ChainScanner // nil: sweep loop is skipped
	Sweeper       core.Sweeper      // nil: sweep loop is skipped
	// DepositConfirmer is the deposit path's second, independent
	// reconciliation source (design doc §9.3). Nil (the default) disables
	// the reconciliation gate entirely -- only TokenConfig.AutoCreditCeiling
	// applies.
	DepositConfirmer    core.DepositConfirmer
	RegistrationRescans core.RegistrationRescanStore
	DeadLetters         DeadLetterRecorder
	// ReorgRecorder durably records reorg anomalies. Required whenever
	// Reader is set (that is what starts the reorg recheck loop): Run
	// refuses to start without it rather than run a detector whose verdict
	// evaporates -- wire it with WithReorgRecorder.
	ReorgRecorder   ReorgRecorder
	Currencies      core.CurrencyStore
	Classifications core.ClassificationStore
	Logger          core.Logger  // defaults to core.NopLogger()
	Metrics         core.Metrics // defaults to core.NopMetrics()
}

// validateCore checks the dependencies required for the deposit ingestion
// path (EnsureDepositAddress / IngestDeposit) -- the minimum viable
// configuration. Watcher/sweep loops have their own additional checks in Run.
func (d OnchainDeps) validateCore() error {
	missing := func(ok bool, name string) string {
		if ok {
			return ""
		}
		return name
	}
	var names []string
	for _, n := range []string{
		missing(d.Registry != nil, "Registry"),
		missing(d.Cursors != nil, "Cursors"),
		missing(d.Booker != nil, "Booker"),
		missing(d.BookingReader != nil, "BookingReader"),
		missing(d.Journals != nil, "Journals"),
		missing(d.TxComposer != nil, "TxComposer"),
		missing(d.DeadLetters != nil, "DeadLetters"),
		missing(d.Currencies != nil, "Currencies"),
		missing(d.Classifications != nil, "Classifications"),
		missing(d.Reader == nil || d.RegistrationRescans != nil, "RegistrationRescans"),
	} {
		if n != "" {
			names = append(names, n)
		}
	}
	if len(names) > 0 {
		return fmt.Errorf("service: onchain: missing required deps %v: %w", names, core.ErrInvalidInput)
	}
	return nil
}

// OnchainOption mutates an Onchain during construction.
type OnchainOption func(*Onchain)

// WithReorgPolicy sets the deep-reorg handling policy. Default: core.ReorgPolicyManual.
func WithReorgPolicy(p core.ReorgPolicy) OnchainOption {
	return func(o *Onchain) { o.reorgPolicy = p }
}

// WithSweepPolicies configures the sweep job's (chain, token) policies. If
// never called, the sweep loop does not run (design doc §0: sweep is
// evaluated per configured policy, none by default).
func WithSweepPolicies(policies ...core.SweepPolicy) OnchainOption {
	return func(o *Onchain) { o.sweepPolicies = policies }
}

// WithPool attaches a *pgxpool.Pool for pg_try_advisory_lock-based
// single-flight on the sweep job (design doc §4). Without a pool, sweep runs
// unconditionally on every replica -- fine for single-instance deployments.
func WithPool(pool *pgxpool.Pool) OnchainOption {
	return func(o *Onchain) { o.pool = pool }
}

// WithDepositConfirmer wires the deposit path's second, independent
// reconciliation source (design doc §9.3). Without it, the reconciliation
// gate is disabled regardless of TokenConfig.ReconcileCeiling -- only the
// threshold gate (TokenConfig.AutoCreditCeiling) applies.
func WithDepositConfirmer(c core.DepositConfirmer) OnchainOption {
	return func(o *Onchain) { o.deps.DepositConfirmer = c }
}

// WithReorgRecorder wires the durable store for reorg anomalies (see
// ReorgRecorder). Required for Run whenever a ChainReader is configured:
// without it the deep-reorg detector's verdict would exist only as a log
// line that stops repeating once the booking ages out of the recheck window
// (G-M8), so Run refuses to start instead of running a detector nobody can
// act on.
func WithReorgRecorder(r ReorgRecorder) OnchainOption {
	return func(o *Onchain) { o.deps.ReorgRecorder = r }
}

// WithShallowReorgMisses sets how many CONSECUTIVE observations of "this
// deposit's transaction is not on chain" are required before a
// below-threshold deposit booking is failed (G-M1). Default: 3.
//
// One observation is not evidence: TxIncluded reports false whenever the
// answering node has not caught up, and the window this check runs in --
// between first sighting and the confirmation threshold -- is exactly when
// nodes disagree most. The resulting transition is IRREVERSIBLE (failed is
// terminal in DepositLifecycle, and the booking's idempotency key resolves
// every future sighting of the same transfer back to it), so a single
// lagging-node answer used to be able to reject a real deposit forever,
// while the deep-reorg path -- same class of evidence, less irreversible
// consequence -- defaults to alert-only. n<=0 restores the default rather
// than disabling the counter.
func WithShallowReorgMisses(n int32) OnchainOption {
	return func(o *Onchain) {
		if n > 0 {
			o.shallowReorgMisses = n
		}
	}
}

// WithDeepReorgMisses sets how many CONSECUTIVE observations of "this
// confirmed deposit's transaction is not on chain" are required before
// ReorgPolicyAutoReverse posts the reversal that debits the holder (M-1).
// Default: defaultDeepReorgMisses, the same 3 the shallow path uses. n<=0
// restores the default rather than disabling the counter.
//
// Under the default ReorgPolicyManual this option changes nothing: detection
// is reported and the anomaly row opened on the FIRST observation either way
// (I-63) -- what the threshold gates is only the irreversible act.
//
// Why it exists: the deep-reorg path used to auto-debit on a single
// TxIncluded=false, while the shallow path -- the same class of evidence,
// with a LESS irreversible consequence -- already required three
// (WithShallowReorgMisses, whose doc comment argues the case). The
// asymmetry was backwards. TxIncluded answers false for any node that has
// not caught up, and chains/evm dials exactly one RPC endpoint per chain
// with no failover, so one false answer is cheap to produce and a reversal
// journal cannot be un-posted by the same loop that posted it.
//
// The counter is in memory, matching recordShallowMiss: a restart resets it,
// which can only DELAY the reversal, never bring one about earlier than the
// threshold allows. The durable half of the fact -- that the anomaly exists
// and when it was first seen -- is the deposit_reorgs row (I-63), which is
// what an operator acts on.
func WithDeepReorgMisses(n int32) OnchainOption {
	return func(o *Onchain) {
		if n > 0 {
			o.deepReorgMisses = n
		}
	}
}

// WithConfirmationEvidenceMisses sets how many CONSECUTIVE observations of
// "the chain does not corroborate this booking" the recheck loop requires
// before parking it for human review instead of crediting it (money-out
// C-2). Default: defaultOnchainMisses, the same evidence bar
// WithDeepReorgMisses and WithShallowReorgMisses use. n<=0 restores the
// default.
//
// Below the threshold the booking simply does not advance -- it stays in
// `confirming` and is re-examined next tick. Nothing is credited on
// uncorroborated evidence at any count; the threshold only decides when a
// disagreement stops being treated as a lagging node and starts being an
// operator's problem.
func WithConfirmationEvidenceMisses(n int32) OnchainOption {
	return func(o *Onchain) {
		if n > 0 {
			o.confirmEvidenceMisses = n
		}
	}
}

// WithWatcherStallAlertAfter sets how many CONSECUTIVE failed forward-scan
// ticks on one chain escalate from a per-tick error to a wedged-watcher
// alert plus a dead-letter row per blocking sighting (G-C1). Default: 3.
//
// A blocking failure already holds the cursor still, so escalation is not
// about stopping anything -- it is about making "this chain has not ingested
// anything for a while, and here is exactly which sighting is in the way"
// visible without waiting for someone to read the logs. n<=0 restores the
// default.
func WithWatcherStallAlertAfter(n int) OnchainOption {
	return func(o *Onchain) {
		if n > 0 {
			o.watcherStallAlertAfter = n
		}
	}
}

// WithWatchInterval sets the per-chain forward-scan tick interval. Default: 15s.
func WithWatchInterval(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.watchInterval = d }
}

// WithMaxBlocksPerScan bounds how many blocks a single forward-scan tick
// covers, so a long watcher outage does not request an unbounded log range
// in one call. Default: 2000.
func WithMaxBlocksPerScan(n int64) OnchainOption {
	return func(o *Onchain) { o.maxBlocksPerScan = n }
}

// WithRescanLookback sets how many blocks below the safe tip every forward
// scan re-covers, regardless of where the cursor is. Default: 128. Zero or
// negative disables it.
//
// This is the detection layer for a cursor that moved without the scanner
// moving it (docs/INVARIANTS.md I-67, 2026-09-03 independent review
// onchain-ops C-1). chain_cursors.last_scanned_block decides which on-chain
// money the ledger is ever told about, and the forward scan never looks back
// (`from` = cursor+1), so a single forged advance made every real deposit in
// the skipped window permanently invisible -- no booking, no event, no
// journal, no entry, and therefore nothing for any reconciliation check to
// notice.
//
// Re-scanning is free of consequence: IngestDeposit is idempotent on
// deposit-{chain}-{tx}-{seq} (I-3), so a sighting seen twice resolves to the
// same booking. The cost is one extra log query per tick per chain, over a
// window bounded by this value.
//
// What it does and does not recover: a jump of up to this many blocks is
// fully re-covered on the next tick, and a jump BEYOND the chain head -- the
// shape the review measured, `SET last_scanned_block = 99999999` -- no longer
// wedges the scanner into its "already past the safe tip, nothing to do"
// branch, so recent deposits keep being ingested while the operator rewinds
// the cursor (ledger_rewind_chain_cursor, migration 029). It does NOT recover
// a window further back than the lookback; that needs the rewind.
func WithRescanLookback(n int64) OnchainOption {
	return func(o *Onchain) { o.rescanLookback = n }
}

// WithRecheckInterval sets the pending/confirming recheck tick interval. Default: 20s.
func WithRecheckInterval(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.recheckInterval = d }
}

// WithReorgRecheckInterval sets the confirmed-deposit deep-reorg recheck tick interval. Default: 5m.
func WithReorgRecheckInterval(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.reorgRecheckInterval = d }
}

// WithDeadLetterSampleInterval sets how often the dead-letter backlog gauge
// is sampled (core.Metrics.DeadLetterBacklog). Default: 5m -- one indexed
// anti-join on a human-scale interval, since what it measures is a queue a
// human works.
func WithDeadLetterSampleInterval(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.deadLetterSampleInterval = d }
}

// WithReorgRecheckWindow bounds the deep-reorg recheck to confirmed deposits
// within this many blocks of the current tip -- older confirmations are
// treated as final, bounding the recheck query's cost. Default: 500.
func WithReorgRecheckWindow(blocks int64) OnchainOption {
	return func(o *Onchain) { o.reorgRecheckWindow = blocks }
}

// WithRegistrationRescanTimeout bounds EnsureDepositAddress's background
// historical rescan (design doc §5-2b). Default: 10m.
func WithRegistrationRescanTimeout(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.registrationRescanTimeout = d }
}

// WithSweepStuckAfter sets how long a "sent" sweep booking waits with no
// on-chain inclusion before a gas-bump retry is attempted. Default: 5m.
func WithSweepStuckAfter(d time.Duration) OnchainOption {
	return func(o *Onchain) { o.sweepStuckAfter = d }
}

// WithMaxSweepBumps bounds gas-bump retries before a stuck sweep booking is
// transitioned to failed and alerted on. Default: 5.
func WithMaxSweepBumps(n int) OnchainOption {
	return func(o *Onchain) { o.maxSweepBumps = n }
}

// WithMaxConcurrentRegistrationRescans bounds how many
// EnsureDepositAddress-triggered background rescans (design doc §5-2b) may
// run at once, so a burst of holder onboarding does not fan out an unbounded
// number of concurrent full-history log scans against the RPC provider.
// Default: 4.
func WithMaxConcurrentRegistrationRescans(n int) OnchainOption {
	return func(o *Onchain) { o.maxConcurrentRescans = n }
}

// Onchain orchestrates crypto deposit ingestion and sweep collection
// (design doc). Construct via NewOnchain and start its background jobs via
// Run; EnsureDepositAddress and IngestDeposit may also be called directly
// (e.g. from an HTTP handler) without Run ever having started.
type Onchain struct {
	deps        OnchainDeps
	chains      core.ChainSet
	reorgPolicy core.ReorgPolicy

	sweepPolicies []core.SweepPolicy
	pool          *pgxpool.Pool

	watchInterval              time.Duration
	maxBlocksPerScan           int64
	rescanLookback             int64
	recheckInterval            time.Duration
	reorgRecheckInterval       time.Duration
	reorgRecheckWindow         int64
	deadLetterSampleInterval   time.Duration
	registrationRescanTimeout  time.Duration
	registrationRescanInterval time.Duration
	sweepStuckAfter            time.Duration
	maxSweepBumps              int
	maxConcurrentRescans       int
	shallowReorgMisses         int32
	deepReorgMisses            int32
	confirmEvidenceMisses      int32
	watcherStallAlertAfter     int

	currencies *currencyResolver
	classes    *classResolver

	sweepMu   sync.Mutex
	sweepTx   map[string]string // booking uid -> latest broadcast tx hash
	sweepBump map[string]int    // booking uid -> gas-bump attempts
	// sweepClock is when this process last had evidence that a sent sweep
	// booking's wait began: the moment it broadcast (or first observed) the
	// tx, refreshed on every gas-bump. recheckSweepSent measures
	// sweepStuckAfter against THIS, not against bookings.updated_at.
	//
	// Two bugs made that necessary. A gas-bump deliberately performs no
	// transition (the booking's ChannelRef must keep pointing at the first
	// broadcast), so updated_at never moved and, once
	// time.Since(updated_at) crossed the threshold once, it stayed crossed
	// -- every subsequent tick bumped again, burning the whole retry budget
	// at the sweep interval instead of at sweepStuckAfter and bidding
	// 1.125^n up a gas spike (G-M4). And updated_at is written by Postgres'
	// clock while time.Since reads this process's, so a few minutes of
	// container clock skew shifted the threshold by the same amount
	// (G-m6). Both endpoints are now this process's own monotonic-ish
	// clock. Cost: a restart restarts the wait, delaying (never
	// anticipating) the next bump -- the same direction as the already
	// documented bump-count reset, see RUNBOOK §15.
	sweepClock map[string]time.Time
	// shallowMiss counts consecutive "tx not on chain" observations per
	// pending/confirming deposit booking -- see WithShallowReorgMisses.
	shallowMissMu sync.Mutex
	shallowMiss   map[string]int32
	// deepMiss counts consecutive "tx not on chain" observations per
	// CONFIRMED deposit booking, gating ReorgPolicyAutoReverse's reversal --
	// see WithDeepReorgMisses. Separate from shallowMiss on purpose: the two
	// count different observations of different bookings at different points
	// in the lifecycle, and sharing one map would let a pre-threshold miss
	// streak carry over into the reversal decision.
	deepMissMu sync.Mutex
	deepMiss   map[string]int32
	// evidenceMiss counts consecutive "the chain does not corroborate this
	// booking" observations per pre-confirmation deposit booking -- see
	// WithConfirmationEvidenceMisses.
	evidenceMissMu sync.Mutex
	evidenceMiss   map[string]int32
	// scanFailures counts consecutive failed forward-scan ticks per chain --
	// see WithWatcherStallAlertAfter.
	scanFailureMu sync.Mutex
	scanFailures  map[int64]int

	// cursorSeen records, per chain, the highest forward-scan cursor value
	// this process has observed and when it observed it advance -- the input
	// to core.Metrics.ChainCursorAdvanceAge (M-8).
	//
	// Read from GetCursor rather than written on SetCursor on purpose: with
	// several replicas only the advisory-lock holder writes, so a follower
	// tracking its own writes would report an ever-growing age while the
	// fleet is perfectly healthy. Observing the value instead means any
	// replica's read of another's progress counts as progress.
	cursorMu   sync.Mutex
	cursorSeen map[int64]cursorObservation

	// reconcileFailures tracks, per booking uid, consecutive
	// DepositConfirmer.ConfirmDeposit errors since the booking last entered
	// "confirming" (mi5 fix, docs/bugs/2026-07-11-m3-security-review.md):
	// reviewGate escalates to review once a booking's count reaches its
	// TokenConfig.ReconcileFailureLimit, instead of retrying the
	// second-source RPC forever. In-memory only -- a process restart resets
	// the count, which only delays escalation (the count restarts from
	// zero on the next failure), it never causes a silent stuck deposit to
	// go unnoticed forever, and it never affects fund safety: reviewGate's
	// fail-closed behavior below the threshold is unchanged.
	reconcileMu       sync.Mutex
	reconcileFailures map[string]int32
}

// cursorObservation is the highest cursor value this process has seen for a
// chain, and the moment it first saw that value -- so "the cursor has not
// moved for N seconds" is answerable on a tick that never gets far enough to
// know the chain tip.
type cursorObservation struct {
	block int64
	at    time.Time
}

// defaultShallowReorgMisses / defaultDeepReorgMisses /
// defaultWatcherStallAlertAfter are the consecutive-observation thresholds
// behind WithShallowReorgMisses, WithDeepReorgMisses and
// WithWatcherStallAlertAfter -- see those options for why each exists. The
// two reorg thresholds are equal deliberately: the deep path's consequence
// (an automatic debit) is at least as irreversible as the shallow path's, so
// it may not be reached on weaker evidence (M-1).
const (
	// defaultOnchainMisses is the shared evidence bar: how many consecutive
	// observations of the same thing the chain has to say before this
	// library acts irreversibly on it. One value, three uses, deliberately
	// (I-69) -- the three decisions differ in what they do, not in how
	// trustworthy one answer from one RPC endpoint is.
	defaultOnchainMisses = int32(3)

	defaultShallowReorgMisses      = defaultOnchainMisses
	defaultDeepReorgMisses         = defaultOnchainMisses
	defaultConfirmationEvidenceMax = defaultOnchainMisses
	defaultWatcherStallAlertAfter  = 3
	// defaultRescanLookback is WithRescanLookback's default: how far below
	// the safe tip every tick re-scans no matter where the cursor sits.
	// 128 blocks is minutes on every chain this library targets and one
	// extra bounded log query per tick.
	defaultRescanLookback = int64(128)
)

// NewOnchain builds an Onchain from deps and chains. Options override the
// zero-valued defaults below (design doc §0/§6 default values).
func NewOnchain(deps OnchainDeps, chains core.ChainSet, opts ...OnchainOption) *Onchain {
	if deps.Logger == nil {
		deps.Logger = core.NopLogger()
	}
	if deps.Metrics == nil {
		deps.Metrics = core.NopMetrics()
	}
	o := &Onchain{
		deps:                       deps,
		chains:                     chains,
		reorgPolicy:                core.ReorgPolicyManual,
		watchInterval:              15 * time.Second,
		maxBlocksPerScan:           2000,
		rescanLookback:             defaultRescanLookback,
		recheckInterval:            20 * time.Second,
		reorgRecheckInterval:       5 * time.Minute,
		reorgRecheckWindow:         500,
		deadLetterSampleInterval:   5 * time.Minute,
		registrationRescanTimeout:  10 * time.Minute,
		registrationRescanInterval: time.Second,
		sweepStuckAfter:            5 * time.Minute,
		maxSweepBumps:              5,
		maxConcurrentRescans:       4,
		shallowReorgMisses:         defaultShallowReorgMisses,
		deepReorgMisses:            defaultDeepReorgMisses,
		confirmEvidenceMisses:      defaultConfirmationEvidenceMax,
		watcherStallAlertAfter:     defaultWatcherStallAlertAfter,
		currencies:                 newCurrencyResolver(),
		classes:                    newClassResolver(),
		sweepTx:                    make(map[string]string),
		sweepBump:                  make(map[string]int),
		sweepClock:                 make(map[string]time.Time),
		shallowMiss:                make(map[string]int32),
		deepMiss:                   make(map[string]int32),
		evidenceMiss:               make(map[string]int32),
		scanFailures:               make(map[int64]int),
		cursorSeen:                 make(map[int64]cursorObservation),
		reconcileFailures:          make(map[string]int32),
	}
	for _, opt := range opts {
		opt(o)
	}
	if o.maxConcurrentRescans <= 0 {
		o.maxConcurrentRescans = 1
	}
	if o.maxBlocksPerScan <= 0 {
		o.maxBlocksPerScan = 2000
	}
	return o
}

func (o *Onchain) log() core.Logger      { return o.deps.Logger }
func (o *Onchain) metrics() core.Metrics { return o.deps.Metrics }

// canonicalFactory returns the (factory, initHash) pair every configured
// chain must share (design doc §2: one salt=holder pair derives the same
// address on every chain). Returns core.ErrInvalidInput if the chain set is
// empty or the chains disagree.
func (o *Onchain) canonicalFactory() (factory, initHash string, err error) {
	if len(o.chains) == 0 {
		return "", "", fmt.Errorf("service: onchain: no chains configured: %w", core.ErrInvalidInput)
	}
	for chainID, cfg := range o.chains {
		if cfg.ScanStartBlock < 0 {
			return "", "", fmt.Errorf("service: onchain: scan_start_block must not be negative for chain %d: %w", chainID, core.ErrInvalidInput)
		}
		if factory == "" {
			factory, initHash = cfg.Factory, cfg.InitHash
			continue
		}
		if cfg.Factory != factory || cfg.InitHash != initHash {
			return "", "", fmt.Errorf("service: onchain: chain set factory/init_hash must match across all chains: %w", core.ErrInvalidInput)
		}
	}
	return factory, initHash, nil
}

// validateAutoCreditCeilings enforces the M3.1 secure-by-default fence
// (design doc §9.2 addendum, docs/bugs/2026-07-11-m3-security-review.md
// MJ1): every configured CreditTokens entry, on every chain, must
// deliberately set TokenConfig.AutoCreditCeiling -- either to a positive
// bound, or to the explicit core.UnboundedAutoCredit sentinel. A token left
// at the zero value is refused here rather than silently treated as
// "unbounded", because that silent default is exactly the pre-M3
// single-source-RPC unbounded-mint trust model M3 exists to close.
//
// Called from both ValidateAutoCreditCeilings (the exported form composition
// roots call right after NewOnchain -- see that method's doc comment) and
// Run() (defense in depth for callers that construct Onchain directly and
// only ever call Run()). Neither call site is optional: a push-only/
// webhook-only consumer that wires Onchain via a composition root but never
// calls Run() (no background jobs needed) still gets this check via
// EnableOnchain -> ValidateAutoCreditCeilings.
// It also runs core.TokenConfig.Validate over every configured token on
// both sides (credit and sweep): Decimals is the sole input to the adapter's
// raw-amount normalization, so a negative or absurd value silently credits
// the wrong order of magnitude (G-M7). This is the startup hook both
// composition-root entry points already call, so token validation rides
// along here rather than adding a third exported validator the facade would
// have to be taught about. The value-vs-chain cross-check itself lives in
// the adapter that can reach the chain: (*evm.ClientSet).VerifyTokenDecimals.
func (o *Onchain) validateAutoCreditCeilings() error {
	for chainID, cfg := range o.chains {
		for _, tokens := range []map[string]core.TokenConfig{cfg.CreditTokens, cfg.SweepTokens} {
			for token, tc := range tokens {
				if err := tc.Validate(); err != nil {
					return fmt.Errorf("service: onchain: chain %d token %q: %w", chainID, token, err)
				}
			}
		}
		for token, tc := range cfg.CreditTokens {
			if !tc.AutoCreditCeilingConfigured() {
				return fmt.Errorf("service: onchain: chain %d token %q has no AutoCreditCeiling configured -- set a positive ceiling to cap unreviewed auto-credit, or core.UnboundedAutoCredit to explicitly accept unbounded single-source-RPC trust (design doc §9.2): %w", chainID, token, core.ErrInvalidInput)
			}
		}
	}
	return nil
}

// ValidateAutoCreditCeilings is the exported form of the M3.1
// secure-by-default startup check (see validateAutoCreditCeilings): every
// CreditTokens entry, on every configured chain, must deliberately set
// AutoCreditCeiling. Composition roots that wire Onchain via NewOnchain
// directly (e.g. ledger.go's EnableOnchain) must call this right after
// construction and refuse to hand back the instance on error -- Run() alone
// is not enough, since some consumers (push-only/webhook-only deployments
// driving IngestDeposit from an HTTP handler with no background jobs) never
// call Run() at all.
func (o *Onchain) ValidateAutoCreditCeilings() error {
	return o.validateAutoCreditCeilings()
}

// validateReconcileFailureLimits enforces the mi5 fix (docs/bugs/2026-07-11-m3-security-review.md
// mi5): whenever the reconciliation gate is actually active for a token
// (OnchainDeps.DepositConfirmer configured and TokenConfig.ReconcileCeiling
// positive), TokenConfig.ReconcileFailureLimit must be a deliberate positive
// integer -- the number of consecutive ConfirmDeposit errors that escalate a
// stuck confirming deposit to review instead of retrying it forever. Left at
// zero, a long-lived second-source outage leaves a legitimate deposit's
// confirming status indistinguishable from "nobody is working on it"
// (working-agreements §3).
//
// Unlike validateAutoCreditCeilings there is no "explicitly unbounded"
// sentinel to accept here: this is an availability fence, not a
// mint-safety one, so a consumer that does not want it simply does not
// activate the reconciliation gate in the first place (leaves
// DepositConfirmer nil or ReconcileCeiling at zero -- design doc §9.3),
// which already makes this field irrelevant.
//
// Called from both ValidateReconcileFailureLimits (the exported form
// composition roots call right after NewOnchain, alongside
// ValidateAutoCreditCeilings) and Run(), same two call sites and same
// rationale as validateAutoCreditCeilings.
func (o *Onchain) validateReconcileFailureLimits() error {
	if o.deps.DepositConfirmer == nil {
		return nil
	}
	for chainID, cfg := range o.chains {
		for token, tc := range cfg.CreditTokens {
			if tc.ReconcileCeiling.IsPositive() && tc.ReconcileFailureLimit <= 0 {
				return fmt.Errorf("service: onchain: chain %d token %q has ReconcileCeiling set but no ReconcileFailureLimit configured -- set a positive limit so a persistent second-source outage escalates a stuck confirming deposit to review instead of retrying forever (mi5, docs/bugs/2026-07-11-m3-security-review.md): %w", chainID, token, core.ErrInvalidInput)
			}
		}
	}
	return nil
}

// ValidateReconcileFailureLimits is the exported form of the mi5 fix's
// startup check (see validateReconcileFailureLimits). Composition roots
// that wire Onchain via NewOnchain directly (e.g. ledger.go's EnableOnchain)
// must call this right after construction, alongside
// ValidateAutoCreditCeilings, and refuse to hand back the instance on
// error -- Run() alone is not enough, for the same push-only/webhook-only
// reason documented on ValidateAutoCreditCeilings.
func (o *Onchain) ValidateReconcileFailureLimits() error {
	return o.validateReconcileFailureLimits()
}

// validateTokenPrecision refuses to start when a configured token's
// Decimals exceeds the exponent of the ledger currency its deposits (or its
// sweep batches) are booked against.
//
// The failure it prevents is silent and total (M-2,
// docs/audits/2026-09-03-independent-review/onchain-ops.md): the adapter
// normalizes a raw on-chain amount to Decimals decimal places -- correctly,
// and VerifyTokenDecimals will even confirm the value against the contract --
// and CreateBooking then refuses it with ErrPrecisionExceeded, which
// core.IsRetryable classifies as permanent, which makes it a dead letter and
// lets the cursor move past. No booking is ever created, so no recheck loop
// can recover it. Every deposit of that token carrying a fraction below the
// currency's exponent is written off, one row at a time, with nothing about
// the configuration having looked wrong.
//
// Neither existing startup check can see it: validateAutoCreditCeilings
// reads only the TokenConfig (it cannot know the currency's exponent), and
// (*evm.ClientSet).VerifyTokenDecimals compares the config against the
// CHAIN. This is the only place both halves are in scope.
//
// Sweep tokens are checked too, for the same reason at a different point: a
// sweep booking carries the batch total and is created against
// SweepTokens[token].CurrencyCode, so an under-scaled currency there fails
// every sweepTick for that (chain, token) instead of dead-lettering.
//
// A currency code that resolves to no currency is NOT this check's business
// (the resolver reports that at ingest time with a better message, and
// dropping a whole deployment for a token nobody deposits would be worse) --
// it is reported as a warning-shaped skip only by not being checked here.
func (o *Onchain) validateTokenPrecision(ctx context.Context) error {
	if o.deps.Currencies == nil {
		return nil
	}
	list, err := o.deps.Currencies.ListCurrencies(ctx, false)
	if err != nil {
		if ctx.Err() != nil {
			// Run is shutting down or was handed a cancelled context -- not a
			// verdict about the configuration. Same reasoning as
			// validateInstalledDepositLifecycle's cancellation branch.
			return nil
		}
		return fmt.Errorf("list currencies: %w", err)
	}
	byCode := make(map[string]core.Currency, len(list))
	for _, c := range list {
		byCode[c.Code] = c
	}
	// Deterministic order, so a deployment with several misconfigured tokens
	// reports the same one every time instead of a different one per restart.
	chainIDs := make([]int64, 0, len(o.chains))
	for chainID := range o.chains {
		chainIDs = append(chainIDs, chainID)
	}
	sort.Slice(chainIDs, func(i, j int) bool { return chainIDs[i] < chainIDs[j] })
	for _, chainID := range chainIDs {
		cfg := o.chains[chainID]
		for _, side := range []struct {
			name   string
			tokens map[string]core.TokenConfig
		}{
			{"credit_tokens", cfg.CreditTokens},
			{"sweep_tokens", cfg.SweepTokens},
		} {
			tokens := make([]string, 0, len(side.tokens))
			for token := range side.tokens {
				tokens = append(tokens, token)
			}
			sort.Strings(tokens)
			for _, token := range tokens {
				tc := side.tokens[token]
				currency, ok := byCode[tc.CurrencyCode]
				if !ok {
					continue
				}
				if tc.Decimals > currency.Exponent {
					return fmt.Errorf("service: onchain: chain %d %s[%q] has decimals=%d but currency %q only has exponent=%d -- every deposit of this token carrying more than %d decimal places would be refused with ErrPrecisionExceeded, dead-lettered, and skipped by the forward scan (a real deposit written off, unrecoverable without a manual replay): raise the currency's exponent or correct the token's decimals: %w",
						chainID, side.name, token, tc.Decimals, currency.Code, currency.Exponent, currency.Exponent, core.ErrInvalidInput)
				}
			}
		}
	}
	return nil
}

// ValidateTokenPrecision is the exported form of the token-decimals ×
// currency-exponent cross-check (see validateTokenPrecision). Unlike
// ValidateAutoCreditCeilings / ValidateReconcileFailureLimits it reads the
// database, so it takes a context and is called from Run() rather than from
// the composition root's construction path -- the same treatment
// validateInstalledDepositLifecycle gets, and for the same reason
// (ledger.EnableOnchain has no context to give it).
//
// A push-only/webhook-only consumer that never calls Run() should call this
// once at startup. What it does NOT need this for is the coarser half:
// core.TokenConfig.Validate already refuses Decimals > 18 outright (no
// currency's exponent can exceed 18), and that runs in
// ValidateAutoCreditCeilings.
func (o *Onchain) ValidateTokenPrecision(ctx context.Context) error {
	return o.validateTokenPrecision(ctx)
}

// validateInstalledDepositLifecycle refuses to start when the deposit
// classification INSTALLED IN THE DATABASE has a cyclic lifecycle.
//
// depositTransitionKey derives Booker.Transition's idempotency key from
// (booking, to_status) alone, and that shortcut is only sound because a
// deposit booking reaches each status at most once in its life -- see its
// doc comment. Nothing enforced that premise against reality, though: the
// only check was a unit test over the `presets.DepositLifecycle` Go
// variable (`presets/lifecycle_acyclic_test.go`), while what this
// orchestration actually drives is whatever lifecycle the consumer's
// composition root installed under code='deposit' via
// SetLifecycleIfEmpty. Install one with a cycle -- e.g. a well-meaning
// failed->confirming "retry the reorg" edge -- and the second visit to a
// status silently resolves to the FIRST visit's idempotency key: the
// transition reports success and does nothing, which on the confirming ->
// confirmed edge means a deposit that never gets credited and never errors
// (F-m10, runtime half). Turning that into a startup refusal is the only
// place the premise can be checked against the installed truth.
//
// Absent or label-only lifecycles are not this check's business: the
// deposit path's other startup checks and CreateBooking itself already
// fail on those, and reporting them here would just duplicate a worse
// error message.
func (o *Onchain) validateInstalledDepositLifecycle(ctx context.Context) error {
	if o.deps.Classifications == nil {
		return nil
	}
	class, err := o.deps.Classifications.GetByCode(ctx, presets.DepositClassificationCode)
	if err != nil {
		if ctx.Err() != nil {
			// Run is shutting down, or was handed an already-cancelled
			// context (every loop below then returns on its first select,
			// so nothing is being gated). This is the only startup check
			// that reads the database, and a cancellation is not a
			// verdict about the lifecycle -- reporting it as one would
			// turn "Run had nothing to do" into an error.
			return nil
		}
		if errors.Is(err, core.ErrNotFound) {
			// Not installed yet. CreateBooking is where that becomes an
			// error, with a message about the missing classification --
			// which is more useful than one about its lifecycle.
			return nil
		}
		return fmt.Errorf("resolve deposit classification: %w", err)
	}
	if class.Lifecycle == nil {
		return nil
	}
	if cycle := lifecycleCycle(class.Lifecycle); len(cycle) > 0 {
		return fmt.Errorf("the installed %q classification's lifecycle has a cycle (%s) -- a deposit booking could then reach the same status twice, and depositTransitionKey keys Booker.Transition on (booking, to_status) alone, so the second visit would silently resolve to the first visit's idempotency key and do nothing: %w",
			presets.DepositClassificationCode, strings.Join(cycle, " -> "), core.ErrInvalidInput)
	}
	return nil
}

// lifecycleCycle returns one cycle in l's transition graph as a readable
// path, or nil when the graph is acyclic. Plain iterative DFS over a graph
// with a handful of nodes -- the point is the startup refusal above, not
// the algorithm.
func lifecycleCycle(l *core.Lifecycle) []string {
	const (
		unvisited = 0
		onStack   = 1
		done      = 2
	)
	state := make(map[core.Status]int, len(l.Transitions))
	var path []core.Status

	var walk func(core.Status) []core.Status
	walk = func(from core.Status) []core.Status {
		state[from] = onStack
		path = append(path, from)
		for _, to := range l.Transitions[from] {
			switch state[to] {
			case onStack:
				// Cut the prefix that is not part of the cycle.
				start := 0
				for i, s := range path {
					if s == to {
						start = i
						break
					}
				}
				return append(append([]core.Status{}, path[start:]...), to)
			case unvisited:
				if cycle := walk(to); cycle != nil {
					return cycle
				}
			}
		}
		path = path[:len(path)-1]
		state[from] = done
		return nil
	}

	starts := make([]core.Status, 0, len(l.Transitions)+1)
	starts = append(starts, l.Initial)
	for from := range l.Transitions {
		starts = append(starts, from)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })
	for _, from := range starts {
		if state[from] != unvisited {
			continue
		}
		path = path[:0]
		if cycle := walk(from); cycle != nil {
			out := make([]string, 0, len(cycle))
			for _, s := range cycle {
				out = append(out, string(s))
			}
			return out
		}
	}
	return nil
}

// EnsureDepositAddress derives holder's CREATE2 deposit address from the
// canonical (factory, initHash) shared across every configured chain,
// registers it (idempotent), and durably enqueues one historical rescan per
// chain before returning -- closing the "deposit sent before registration"
// gap without relying on a request-scoped or fire-and-forget goroutine.
func (o *Onchain) EnsureDepositAddress(ctx context.Context, holder int64) (*core.DepositAddress, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, err
	}
	factory, initHash, err := o.canonicalFactory()
	if err != nil {
		return nil, err
	}
	addr, err := core.DeriveDepositAddress(factory, initHash, holder)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: ensure deposit address: %w", err)
	}
	da, err := o.deps.Registry.EnsureAddress(ctx, core.AddressRegistrationInput{
		AccountHolder: holder,
		Address:       addr,
		Factory:       factory,
		InitHash:      initHash,
	})
	if err != nil {
		return nil, fmt.Errorf("service: onchain: ensure deposit address: %w", err)
	}

	if o.deps.Reader != nil {
		jobs := make([]core.RegistrationRescan, 0, len(o.chains))
		for chainID, cfg := range o.chains {
			jobs = append(jobs, core.RegistrationRescan{
				ChainID: chainID, Address: da.Address, NextBlock: cfg.ScanStartBlock,
			})
		}
		if err := o.deps.RegistrationRescans.EnqueueRegistrationRescans(ctx, jobs); err != nil {
			return nil, fmt.Errorf("service: onchain: ensure deposit address: enqueue registration rescan: %w", err)
		}
	}
	return da, nil
}

// runRegistrationRescansOnce leases a bounded batch and advances each job by
// one RPC-sized block window. Progress is persisted only after every sighting
// in the window has been ingested successfully.
//
// Returns the tick's outcome so runLoop can count it (M-9). Every failure
// here is ALSO persisted (RetryRegistrationRescan) and counted
// (RegistrationRescanFailed), so the returned error is not the only record;
// what it adds is that the JOB reports a failed tick rather than a completed
// one, which is what an "is this loop working" alert reads.
func (o *Onchain) runRegistrationRescansOnce(ctx context.Context) error {
	jobs, err := o.deps.RegistrationRescans.ClaimRegistrationRescans(ctx, o.maxConcurrentRescans, o.registrationRescanTimeout)
	if err != nil {
		o.log().Error("service: onchain: claim registration rescans failed", "error", err)
		return fmt.Errorf("claim registration rescans: %w", err)
	}
	var (
		wg    sync.WaitGroup
		errMu sync.Mutex
		errs  []error
	)
	for _, job := range jobs {
		job := job
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobCtx, cancel := context.WithTimeout(ctx, o.registrationRescanTimeout)
			defer cancel()
			if err := o.processRegistrationRescan(jobCtx, job); err != nil {
				delay := time.Second << min(int(job.Attempts), 6)
				// Persist the retry on a context detached from the parent's
				// cancellation: during shutdown ctx is already cancelled and
				// the retry record would be lost, leaving the job to be
				// recovered only by lease expiry. Same shape as rollup.go's
				// claim-release paths. See cleanupContext.
				cleanupCtx, cleanupCancel := cleanupContext(ctx)
				if retryErr := o.deps.RegistrationRescans.RetryRegistrationRescan(cleanupCtx, job.UID, err.Error(), time.Now().Add(delay), job.Attempts); retryErr != nil {
					o.log().Error("service: onchain: persist registration rescan retry failed", "uid", job.UID, "error", retryErr)
				}
				cleanupCancel()
				o.log().Error("service: onchain: registration rescan failed", "chain_id", job.ChainID, "address", job.Address, "error", err)
				o.metrics().RegistrationRescanFailed(job.ChainID)
				errMu.Lock()
				errs = append(errs, fmt.Errorf("rescan %s (chain %d, address %s): %w", job.UID, job.ChainID, job.Address, err))
				errMu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (o *Onchain) processRegistrationRescan(ctx context.Context, job core.RegistrationRescan) error {
	latest, err := o.deps.Reader.LatestBlock(ctx, job.ChainID)
	if err != nil {
		return fmt.Errorf("latest block: %w", err)
	}
	// Same rollback depth as the forward scan (I-53): a historical rescan
	// that ran all the way to the head would mark blocks scanned that a
	// reorg can still replace, and this job -- unlike the watcher -- runs
	// exactly once per address, so there is no later tick to catch the
	// replacement.
	safeTip := latest - int64(confirmationDepth(o.chains[job.ChainID])) + 1
	if job.NextBlock > safeTip {
		// Caught up with the safe frontier: this address's history is
		// covered, and the still-unsafe tip region belongs to the watcher,
		// whose own cursor is bounded by the same frontier and whose address
		// set now includes this address.
		return o.deps.RegistrationRescans.AdvanceRegistrationRescan(ctx, job.UID, job.NextBlock, true, job.Attempts)
	}
	to := job.NextBlock + o.maxBlocksPerScan - 1
	if to > safeTip {
		to = safeTip
	}
	sightings, err := o.deps.Reader.FetchDeposits(ctx, job.ChainID, job.NextBlock, to, []string{job.Address})
	if err != nil {
		return fmt.Errorf("fetch deposits [%d,%d]: %w", job.NextBlock, to, err)
	}
	for _, sighting := range sightings {
		if _, err := o.IngestDeposit(ctx, sighting); err != nil {
			if permanentIngestFailure(err) {
				// Deterministic rejection: dead-letter it and keep going,
				// for the same reason the watcher does (scanChainOnce) --
				// one unbookable sighting must not wedge this address's
				// whole history behind it. Everything else still returns,
				// leaving NextBlock untouched for the retry.
				o.recordIngestDeadLetter(ctx, sighting, err)
				o.log().Error("service: onchain: registration rescan: ingest permanently rejected, dead-lettered and skipped",
					"chain_id", sighting.ChainID, "address", job.Address, "tx_hash", sighting.TxHash, "txlog_seq", sighting.TxLogSeq, "error", err)
				continue
			}
			return fmt.Errorf("ingest deposit %s/%d: %w", sighting.TxHash, sighting.TxLogSeq, err)
		}
	}
	return o.deps.RegistrationRescans.AdvanceRegistrationRescan(ctx, job.UID, to+1, to >= safeTip, job.Attempts)
}

// IngestDeposit is the single orchestration entry point both ingestion
// paths -- the chains/evm watcher and the channel/onchain webhook -- funnel
// into (design doc §3). Returns (nil, nil) for sightings this ledger has no
// business booking (unregistered address, non-whitelisted token): not an
// error, just nothing to do.
func (o *Onchain) IngestDeposit(ctx context.Context, s core.DepositSighting) (*core.Booking, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, err
	}
	if err := s.Validate(); err != nil {
		return nil, fmt.Errorf("service: onchain: ingest deposit: %w", err)
	}

	cfg, ok := o.chains[s.ChainID]
	if !ok {
		o.log().Info("service: onchain: ingest deposit: chain not configured, ignoring", "chain_id", s.ChainID)
		return nil, nil
	}
	tokenKey := strings.ToLower(s.Token)
	tokenCfg, ok := cfg.CreditTokens[tokenKey]
	if !ok {
		o.log().Info("service: onchain: ingest deposit: token not in credit allowlist, ignoring", "chain_id", s.ChainID, "token", tokenKey)
		return nil, nil
	}

	addr, err := core.ChecksumAddress(s.To)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: ingest deposit: %w", err)
	}
	// Normalize tx_hash at the boundary, exactly once, like Token (ToLower)
	// and To (ChecksumAddress) just above. EVM hashes are case-insensitive but
	// stored verbatim: the watcher path emits lowercase (chains/evm reader) but
	// a webhook producer may send mixed/upper case. Without this, "0xAB…" and
	// "0xab…" derive different idempotency keys and channel refs, so the same
	// on-chain transfer would book twice (golang.md: external identifiers are
	// normalized once, at the boundary — Token and To already are).
	txHash := strings.ToLower(s.TxHash)
	da, err := o.deps.Registry.GetByAddress(ctx, addr)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			o.log().Warn("service: onchain: ingest deposit: sighting to unregistered address, ignoring", "chain_id", s.ChainID, "to", addr, "tx_hash", txHash)
			return nil, nil
		}
		return nil, fmt.Errorf("service: onchain: ingest deposit: %w", err)
	}

	currencyUID, err := o.currencies.resolve(ctx, o.deps.Currencies, tokenCfg.CurrencyCode)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: ingest deposit: %w", err)
	}

	idemKey := depositIdempotencyKey(s.ChainID, txHash, s.TxLogSeq)
	booking, err := o.deps.Booker.CreateBooking(ctx, core.CreateBookingInput{
		ClassificationCode: presets.DepositClassificationCode,
		AccountHolder:      da.AccountHolder,
		CurrencyUID:        currencyUID,
		Amount:             s.Amount,
		IdempotencyKey:     idemKey,
		ChannelName:        onchainChannelName,
		// Confirmations is deliberately excluded (design doc §3): it varies
		// across observations of the same transfer and CreateBooking's
		// idempotency check compares Metadata, so including it would make
		// the watcher and webhook paths derive divergent "payloads" for the
		// same sighting and spuriously ErrConflict.
		//
		// block_number IS included, unlike Confirmations -- the recheck loop
		// (recheckOneDeposit/recheckOneConfirmedDeposit below) needs it back
		// from the booking to recompute confirmations without re-scanning
		// the chain, so it must be persisted somewhere reachable even for a
		// booking that never advances past "pending" (e.g. a crash between
		// this call and the pending->confirming transition below). It is
		// also observation-variant (a reorg can re-mine the same tx into a
		// different block between two observations of the identical
		// idempotency key), so postgres's ensureBookingMatchesInput
		// (postgres/idempotency_match.go's bookingMetadataMatches)
		// deliberately excludes this one key from its equality check --
		// everything else here is still compared exactly.
		Metadata: map[string]string{
			"chain_id":     strconv.FormatInt(s.ChainID, 10),
			"tx_hash":      txHash,
			"txlog_seq":    strconv.FormatInt(int64(s.TxLogSeq), 10),
			"token":        tokenKey,
			"block_number": strconv.FormatInt(s.BlockNumber, 10),
		},
	})
	if err != nil {
		if errors.Is(err, core.ErrConflict) {
			// Through recordIngestDeadLetter, not RecordDeadLetter directly:
			// this branch used to write the row and skip the counter, so a
			// webhook-only deployment -- which never runs the watcher path
			// that does count -- dead-lettered deposits with
			// ledger_deposit_ingest_dead_lettered_total sitting at zero
			// (2026-09-03 re-check, onchain-ops).
			//
			// Which conflict it is matters to whoever gets paged, so the
			// reason is resolved before recording: an idempotency-key
			// conflict is a normalization bug on the producing side, while
			// an identity conflict means some OTHER booking already claims
			// this transfer -- a row that, since migration 032, can only
			// have come from somewhere other than this path.
			o.recordIngestDeadLetter(ctx, s, o.classifyIngestConflict(ctx, s, txHash, idemKey, err))
		}
		return nil, fmt.Errorf("service: onchain: ingest deposit: create booking: %w", err)
	}

	return o.advanceConfirmation(ctx, booking, s.Confirmations, depositChannelRef(txHash, s.TxLogSeq), cfg)
}

// errDepositIdentityTaken marks the conflict where another booking already
// holds this sighting's (chain, transaction, log position) -- migration
// 032's uq_bookings_deposit_identity, or its application-level twin. It is
// its own sentinel so deadLetterReason can label it, and so the honest
// ingestion path's refusal is never confused with an idempotency-key
// conflict, which is a different defect with a different fix.
var errDepositIdentityTaken = errors.New("another booking already holds this transfer")

// classifyIngestConflict turns CreateBooking's ErrConflict into the cause
// recorded on the dead letter, distinguishing the two conflicts that reach
// here.
//
// Since migration 032 there are two ways to conflict on one sighting: the
// idempotency key (some earlier row claims deposit-{chain}-{tx}-{seq} with a
// DIFFERENT payload -- design doc §6's normalization bug) and the deposit
// identity index (some row claims the transfer itself, under any key). The
// second is new, and it is the one that can strand an HONEST deposit: a
// write-scope API key can POST /bookings a deposit-classification booking
// carrying any metadata it likes, including a real transfer's identity,
// BEFORE the watcher gets there. The ledger must not silently lose the real
// deposit behind that: the row says which booking is in the way, the counter
// says it happened, and docs/RUNBOOK.md section 18 says what to do.
func (o *Onchain) classifyIngestConflict(ctx context.Context, s core.DepositSighting, txHash, idemKey string, cause error) error {
	if o.deps.BookingReader == nil {
		return cause
	}
	holders, lookupErr := o.deps.BookingReader.BookingsForDepositIdentity(ctx, s.ChainID, txHash, s.TxLogSeq)
	if lookupErr != nil {
		// Not knowing which conflict this is does not change that it IS one;
		// record the original cause rather than dropping the dead letter.
		o.log().Error("service: onchain: ingest deposit: could not tell an identity conflict from a key conflict",
			"chain_id", s.ChainID, "tx_hash", txHash, "txlog_seq", s.TxLogSeq, "error", lookupErr)
		return cause
	}
	for _, other := range holders {
		if other.IdempotencyKey == idemKey {
			continue // our own earlier row: an ordinary key conflict
		}
		o.log().Error("service: onchain: deposit.identity_already_booked: a real deposit could not be booked because another booking already claims its transfer",
			"chain_id", s.ChainID, "tx_hash", txHash, "txlog_seq", s.TxLogSeq,
			"amount", s.Amount.String(), "holding_booking_uid", other.UID,
			"holding_booking_status", other.Status, "holding_booking_key", other.IdempotencyKey)
		return fmt.Errorf("%w: booking %s (status %s, key %s) claims %s#%d: %w",
			errDepositIdentityTaken, other.UID, other.Status, other.IdempotencyKey, txHash, s.TxLogSeq, cause)
	}
	return cause
}

func depositIdempotencyKey(chainID int64, txHash string, txLogSeq int32) string {
	return fmt.Sprintf(core.IdempotencyPrefixDeposit+"%d-%s-%d", chainID, txHash, txLogSeq)
}

// depositChannelRef qualifies a tx hash with its txlog_seq before using it as
// a booking's ChannelRef. bookings has a UNIQUE (channel_name, channel_ref)
// index (migration 012) -- a single transaction can carry more than one
// Transfer log crediting our registered addresses, and each becomes its own
// booking (see depositIdempotencyKey), so the raw tx hash alone is not
// unique enough to be the shared "onchain" channel's ChannelRef.
func depositChannelRef(txHash string, txLogSeq int32) string {
	return fmt.Sprintf("%s#%d", txHash, txLogSeq)
}

// depositTransitionKey derives Booker.Transition's mandatory idempotency key
// (I-3) for a step in the deposit lifecycle (pending -> confirming ->
// confirmed|failed|review; review -> confirmed|failed -- presets/deposit.go).
// DepositLifecycle has no cycles: every status is reached at most once per
// booking, ever. That makes the booking's own identity enough to key on --
// it is itself derived deterministically from the triggering deposit
// sighting (depositIdempotencyKey, via CreateBooking's idempotent create),
// so two observations of the same on-chain event always resolve to the same
// booking and therefore the same key here, while two different bookings
// (necessarily different deposits) never collide. Unlike the sweep saga
// below, there is no revisit to guard against, so (booking, to_status) alone
// is a safe key -- see TransitionInput.IdempotencyKey's doc comment for why
// that shortcut is NOT safe in general.
//
// "DepositLifecycle has no cycles" is a claim about the lifecycle actually
// INSTALLED under code='deposit', not about the presets Go variable the
// consumer may or may not have installed. Onchain.Run therefore checks it
// against the database at startup and refuses to run otherwise
// (validateInstalledDepositLifecycle) -- before that check existed, the
// premise was asserted only by a unit test over the Go variable, so a
// consumer who installed a cyclic lifecycle got silent no-op transitions
// (the second visit to a status resolving to the first visit's key) rather
// than any error at all (F-m10).
func depositTransitionKey(bookingUID string, toStatus core.Status) string {
	return fmt.Sprintf(core.IdempotencyPrefixDeposit+"%s-%s", toStatus, bookingUID)
}

// advanceConfirmation pushes booking through pending -> confirming ->
// confirmed|review as confirmations allows, sharing logic between
// IngestDeposit's first-seen call and the pending/confirming recheck loop's
// re-invocation. channelRef is the booking's ChannelRef value
// (depositChannelRef's output), not a raw tx hash. "review" is included
// alongside the terminal statuses in the early no-op switch below
// deliberately (design doc §9.1): only a human calling ApproveReview /
// RejectReview may move a booking out of review, never this function --
// e.g. a webhook/watcher re-observing an already-reviewed sighting must be a
// no-op here, not re-evaluate the gate.
func (o *Onchain) advanceConfirmation(ctx context.Context, booking *core.Booking, confirmations int32, channelRef string, cfg core.ChainConfig) (*core.Booking, error) {
	switch booking.Status {
	case "confirmed", "failed", "expired", "review":
		return booking, nil
	case "pending":
		if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
			BookingUID:     booking.UID,
			ToStatus:       "confirming",
			ChannelRef:     channelRef,
			Source:         onchainSource,
			IdempotencyKey: depositTransitionKey(booking.UID, "confirming"),
		}); err != nil {
			return nil, fmt.Errorf("advance to confirming: %w", err)
		}
		booking.Status = "confirming"
		fallthrough
	case "confirming":
		if confirmations < cfg.Confirmations {
			return booking, nil
		}

		// M3 compensating controls (design doc §9): before ever posting the
		// journal that credits this deposit, check whether it must instead
		// be parked for human review.
		//
		// The two-value lookup is deliberate (G-M6): a missing entry used to
		// collapse into a zero-valued TokenConfig, whose non-positive
		// ceilings turned BOTH gates off and auto-credited any amount. That
		// is reachable without any attacker -- a token delisted from
		// CreditTokens (delayed listing, contract migration, config
		// rollback) leaves its already-confirming bookings to be driven here
		// by the recheck loop, and the startup validation can only see
		// tokens that are still configured. "Not configured" and "configured
		// with no ceiling" must not be the same value.
		tc, tokenConfigured := cfg.CreditTokens[strings.ToLower(booking.Metadata["token"])]
		reason, err := o.reviewGate(ctx, booking, tc, tokenConfigured)
		if err != nil {
			return nil, fmt.Errorf("advance to confirmed: review gate: %w", err)
		}
		if reason != "" {
			return o.routeToReview(ctx, booking, channelRef, reason)
		}

		refreshed, err := o.postDepositConfirmedJournal(ctx, booking, channelRef, "")
		if err != nil {
			return nil, fmt.Errorf("advance to confirmed: %w", err)
		}
		return refreshed, nil
	default:
		return booking, nil
	}
}

// Review reasons recorded on a deposit booking's review-transition metadata
// and on the emitted deposit.review_required signal (design doc §9.1/§9.4).
const (
	reviewReasonOverCeiling       = "over_ceiling"
	reviewReasonReconcileMismatch = "reconcile_mismatch"
	// reviewReasonReconcileUnavailable is recorded when the second-source
	// reconciliation RPC (OnchainDeps.DepositConfirmer) has failed
	// TokenConfig.ReconcileFailureLimit consecutive times for this booking
	// (mi5 fix, docs/bugs/2026-07-11-m3-security-review.md): rather than
	// retrying forever and leaving a legitimate deposit silently stuck in
	// "confirming" (working-agreements §3), it is parked for human review,
	// same as the other review reasons.
	reviewReasonReconcileUnavailable = "reconcile_unavailable"
	// reviewReasonTokenUnconfigured is recorded when the booking's token is
	// no longer in the chain's CreditTokens allowlist by the time it reaches
	// its confirmation threshold (G-M6). Its ceilings are then unknowable,
	// and "unknowable" must not read as "unbounded" -- the deposit is real,
	// so it is parked for a human rather than rejected, but it is never
	// auto-credited.
	reviewReasonTokenUnconfigured = "token_unconfigured"
	// reviewReasonOnchainUnverified is recorded when the chain does not
	// corroborate a booking the recheck loop is about to credit
	// (corroborateBeforeConfirm): the transaction is not on chain, or the
	// log it names does not carry the amount / token / recipient the booking
	// claims. money-out C-2, docs/audits/2026-09-03-independent-review/money-out.md.
	reviewReasonOnchainUnverified = "onchain_unverified"
	// reviewReasonShallowReorgReturned labels the metrics signal emitted
	// when a deposit this watcher failed as a shallow reorg turns out to be
	// on chain after all (G-M1). It is not a booking status -- nothing can
	// move a terminal booking into review -- it is the label under which
	// "a human must credit this by hand" is counted.
	reviewReasonShallowReorgReturned = "shallow_reorg_returned"
	// reviewReasonMetaKey is the TransitionInput.Metadata key routeToReview
	// records reviewReasonOverCeiling/reviewReasonReconcileMismatch/
	// reviewReasonReconcileUnavailable under.
	reviewReasonMetaKey = "review_reason"
	// rejectReasonMetaKey is the TransitionInput.Metadata key RejectReview
	// records its caller-supplied reason under.
	rejectReasonMetaKey = "reject_reason"
	// approvedByMetaKey / rejectedByMetaKey record the caller-supplied actor
	// identity (design doc §9.4 addendum, MJ2: approve/reject is the
	// highest-privilege action on the deposit path -- it directly triggers
	// minting -- and must be attributable). ApproveReview/RejectReview leave
	// these unset (no key written) when actor is "" (no authenticated
	// identity available), rather than writing an empty string -- see each
	// method's doc comment.
	approvedByMetaKey = "approved_by"
	rejectedByMetaKey = "rejected_by"
)

// reviewGate decides whether a confirming deposit that has reached its
// confirmation threshold may proceed straight to confirmed, or must be
// routed to human review first (design doc §9: RPC is the deposit path's
// single trusted oracle, and threshold-gate + reconciliation are its only
// compensating controls). Returns "" when the booking may proceed, or one of
// reviewReasonOverCeiling / reviewReasonReconcileMismatch /
// reviewReasonReconcileUnavailable when it must not.
//
// The reconciliation RPC call (DepositConfirmer.ConfirmDeposit) happens
// here, deliberately outside any DB transaction -- golang.md forbids
// external calls inside a tx, and this always runs before
// postDepositConfirmedJournal ever opens TxComposer.RunInTx.
//
// mi5 fix: a ConfirmDeposit error below tc.ReconcileFailureLimit still
// returns (reason="", err!=nil), same as before -- advanceConfirmation
// surfaces it, the caller logs it, and the next recheck tick retries
// (fail-closed, no journal posted). Only once the booking's consecutive
// failure count reaches the limit does this method return
// (reviewReasonReconcileUnavailable, nil) instead, so the booking is routed
// to review rather than retried forever.
// tokenConfigured must be the second return of the CreditTokens map lookup,
// not something derived from tc: only the caller can tell "no entry" from
// "an entry with everything left at zero", and G-M6 is exactly what happens
// when those two collapse into one value. A booking whose token is no longer
// configured goes to review unconditionally -- ceilings that cannot be read
// cannot be satisfied.
func (o *Onchain) reviewGate(ctx context.Context, booking *core.Booking, tc core.TokenConfig, tokenConfigured bool) (reason string, err error) {
	if !tokenConfigured {
		return reviewReasonTokenUnconfigured, nil
	}
	if tc.AutoCreditCeiling.IsPositive() && booking.Amount.GreaterThan(tc.AutoCreditCeiling) {
		return reviewReasonOverCeiling, nil
	}
	if o.deps.DepositConfirmer == nil || !tc.ReconcileCeiling.IsPositive() || booking.Amount.LessThanOrEqual(tc.ReconcileCeiling) {
		return "", nil
	}

	chainID, txHash, txLogSeq, _, ok := parseDepositMeta(booking.Metadata)
	if !ok {
		return "", fmt.Errorf("reconcile: booking %s missing identity metadata", booking.UID)
	}
	amount, included, err := o.deps.DepositConfirmer.ConfirmDeposit(ctx, chainID, txHash, txLogSeq)
	if err != nil {
		if o.recordReconcileFailure(booking.UID, tc.ReconcileFailureLimit) {
			return reviewReasonReconcileUnavailable, nil
		}
		return "", fmt.Errorf("reconcile: %w", err)
	}
	o.clearReconcileFailure(booking.UID)
	if !included || !amount.Equal(booking.Amount) {
		return reviewReasonReconcileMismatch, nil
	}
	return "", nil
}

// recordReconcileFailure increments booking uid's consecutive
// ConfirmDeposit-error count and reports whether it has now reached limit
// (mi5 fix). validateReconcileFailureLimits requires limit to be positive
// whenever this is reachable through a validated composition root
// (DepositConfirmer configured and ReconcileCeiling positive for this
// token) -- see that method's doc comment. limit<=0 here means a caller
// invoked IngestDeposit/the recheck loop directly without going through
// that gate (e.g. a test, or a push-only consumer that skips Run()): treat
// it the same as "escalation not configured" and never escalate, rather
// than tripping on the very first failure -- the unconfigured case is a
// startup-time error, not a runtime one. Reaching the limit clears the
// count, since the booking is about to leave "confirming" for "review" and
// reviewGate will never be called for it again (advanceConfirmation no-ops
// on "review").
func (o *Onchain) recordReconcileFailure(bookingUID string, limit int32) bool {
	if limit <= 0 {
		return false
	}
	o.reconcileMu.Lock()
	defer o.reconcileMu.Unlock()
	o.reconcileFailures[bookingUID]++
	if o.reconcileFailures[bookingUID] >= limit {
		delete(o.reconcileFailures, bookingUID)
		return true
	}
	return false
}

// clearReconcileFailure resets booking uid's consecutive-failure count
// (mi5 fix) -- called on every successful ConfirmDeposit call, since the
// escalation threshold counts *consecutive* failures, not failures overall.
func (o *Onchain) clearReconcileFailure(bookingUID string) {
	o.reconcileMu.Lock()
	defer o.reconcileMu.Unlock()
	delete(o.reconcileFailures, bookingUID)
}

// routeToReview transitions a confirming deposit to review instead of
// confirmed (design doc §9.1) -- no journal is posted; the booking's
// account_holder balance does not move (I-21) until a human calls
// ApproveReview or RejectReview.
func (o *Onchain) routeToReview(ctx context.Context, booking *core.Booking, channelRef, reason string) (*core.Booking, error) {
	if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
		BookingUID:     booking.UID,
		ToStatus:       "review",
		ChannelRef:     channelRef,
		Source:         onchainSource,
		Metadata:       map[string]string{reviewReasonMetaKey: reason},
		IdempotencyKey: depositTransitionKey(booking.UID, "review"),
	}); err != nil {
		return nil, fmt.Errorf("route to review: %w", err)
	}

	chainID, _, _, _, _ := parseDepositMeta(booking.Metadata)
	o.log().Warn("service: onchain: deposit.review_required", "booking_uid", booking.UID, "reason", reason, "amount", booking.Amount.String(), "chain_id", chainID)
	o.metrics().DepositReviewRequired(chainID, reason)

	refreshed, err := o.deps.BookingReader.GetBooking(ctx, booking.UID)
	if err != nil {
		return nil, fmt.Errorf("route to review: reload booking: %w", err)
	}
	return refreshed, nil
}

// postDepositConfirmedJournal transitions booking to confirmed and posts its
// deposit_confirm journal atomically, cross-linked via EventUID (design doc
// §3) -- shared by advanceConfirmation's normal confirming->confirmed path
// (actor "": system/watcher-driven, nobody to attribute) and ApproveReview's
// review->confirmed path (design doc §9.4), so the two can never diverge on
// how a deposit's journal gets posted.
//
// actor is the human/API-key identity that triggered this posting (MJ2:
// approve is the highest-privilege action on the deposit path). "" means
// "no actor to record" (the normal automatic path) -- in that case
// approvedByMetaKey is left off the transition/journal metadata entirely,
// rather than written as an empty string.
//
// Signing (design doc §7.5): this is P5's headline use case (M5: forged
// deposit accounting is exactly what per-journal signing exists to
// defeat), and it is composed via RunInTx -- so it is exactly the path
// that always posted unsigned before this fix, regardless of whether an
// Attestor was configured. AuthorizeTemplate runs BEFORE RunInTx opens
// (the only safe point to call an Attestor); the result is posted via
// PostAuthorized instead of ExecuteTemplate, which never calls the
// Attestor and is therefore safe from inside the transaction.
//
// EventUID: the event this journal links to is minted by booker.Transition
// INSIDE the transaction below, so it cannot be known at AuthorizeTemplate
// time -- but CanonicalJournalDigest never covers EventUID (Team Lead's
// 2026-08-21 ruling, board #12/#13: it is provenance metadata, not posting
// intent, and an earlier draft of this fix that signed with EventUID=""
// would have made VerifyJournalAuth spuriously reject every legitimately
// signed, event-linked journal). authorized.Input.EventUID is set to the
// real event uid just before PostAuthorized purely for the FK link; doing
// so never invalidates authorized.Digest/Signature. The event/journal
// link remains a DB-structural guarantee (I-10 + 045's set-once FK), never
// a cryptographic one -- signing could not add atomicity to it anyway.
func (o *Onchain) postDepositConfirmedJournal(ctx context.Context, booking *core.Booking, channelRef, actor string) (*core.Booking, error) {
	var transitionMeta, journalMeta map[string]string
	if actor != "" {
		transitionMeta = map[string]string{approvedByMetaKey: actor}
		journalMeta = map[string]string{approvedByMetaKey: actor}
	}

	authorized, err := o.deps.TxComposer.AuthorizeTemplate(ctx, depositConfirmTemplate, core.TemplateParams{
		HolderID:       booking.AccountHolder,
		CurrencyUID:    booking.CurrencyUID,
		IdempotencyKey: core.IdempotencyPrefixDeposit + "confirm-" + booking.UID,
		Amounts:        map[string]decimal.Decimal{"amount": booking.Amount},
		Source:         onchainSource,
		Metadata:       journalMeta,
	})
	if err != nil {
		return nil, fmt.Errorf("authorize deposit confirm journal: %w", err)
	}

	err = o.deps.TxComposer.RunInTx(ctx, func(ctx context.Context, booker core.Booker, journals core.JournalWriter) error {
		evt, err := booker.Transition(ctx, core.TransitionInput{
			BookingUID:     booking.UID,
			ToStatus:       "confirmed",
			ChannelRef:     channelRef,
			Amount:         booking.Amount,
			Source:         onchainSource,
			Metadata:       transitionMeta,
			IdempotencyKey: depositTransitionKey(booking.UID, "confirmed"),
		})
		if err != nil {
			return err
		}
		authorized.Input.EventUID = evt.UID
		_, err = journals.PostAuthorized(ctx, authorized)
		return err
	})
	if err != nil {
		return nil, err
	}
	// Re-fetch: the RunInTx callback posted a journal and backfilled
	// bookings.journal_id atomically (design doc: EventUID cross-link) --
	// the in-memory booking passed into this function predates that write,
	// so its JournalUID/Status would otherwise be reported stale.
	refreshed, err := o.deps.BookingReader.GetBooking(ctx, booking.UID)
	if err != nil {
		return nil, fmt.Errorf("reload booking: %w", err)
	}
	return refreshed, nil
}

// requireDepositBooking loads bookingUID and verifies it is actually a
// deposit booking (mi1, design doc §9.4 addendum): ApproveReview/RejectReview
// only make sense against the deposit lifecycle's "review" status, and
// today no other classification ever reaches "review" -- but that is a
// coincidence of the currently-installed presets, not something the
// classification's own lifecycle enforces. Without this check, a future
// classification that reuses the "review" status name would let a
// ScopeWrite caller drive it to "confirmed" through the deposit
// approve/reject endpoints, forcing it through depositConfirmTemplate.
func (o *Onchain) requireDepositBooking(ctx context.Context, bookingUID string) (*core.Booking, error) {
	booking, err := o.deps.BookingReader.GetBooking(ctx, bookingUID)
	if err != nil {
		return nil, err
	}
	depositUID, err := o.classes.resolve(ctx, o.deps.Classifications, presets.DepositClassificationCode)
	if err != nil {
		return nil, fmt.Errorf("resolve deposit classification: %w", err)
	}
	if booking.ClassificationUID != depositUID {
		return nil, fmt.Errorf("booking %s is not a deposit booking: %w", bookingUID, core.ErrConflict)
	}
	return booking, nil
}

// ApproveReview approves a deposit booking parked in review (design doc
// §9.4), posting its deposit_confirm journal via the same
// postDepositConfirmedJournal path advanceConfirmation's normal
// confirming->confirmed transition uses (EventUID cross-link, I-21).
//
// actor identifies who approved this (MJ2: audit attribution for the
// deposit path's highest-privilege action) -- typically the authenticated
// API key's name (server/handler_deposit_reviews.go). "" records no actor
// (see postDepositConfirmedJournal's doc comment).
//
// Idempotent: calling it again once the booking is already confirmed
// (i.e. a prior ApproveReview call already succeeded) is a no-op returning
// the current booking. Calling it on any other non-review status is
// core.ErrConflict.
func (o *Onchain) ApproveReview(ctx context.Context, bookingUID, actor string) (*core.Booking, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, err
	}
	booking, err := o.requireDepositBooking(ctx, bookingUID)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: approve review: %w", err)
	}
	switch booking.Status {
	case "confirmed":
		return booking, nil
	case "review":
		// proceed below
	default:
		return nil, fmt.Errorf("service: onchain: approve review: booking %s is %s, not review: %w", bookingUID, booking.Status, core.ErrConflict)
	}

	refreshed, err := o.postDepositConfirmedJournal(ctx, booking, booking.ChannelRef, actor)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: approve review: %w", err)
	}
	o.log().Warn("service: onchain: deposit.review_approved", "booking_uid", booking.UID, "amount", booking.Amount.String(), "actor", actor)
	return refreshed, nil
}

// RejectReview rejects a deposit booking parked in review, transitioning it
// to failed with no journal ever posted (I-21) -- the deposit is never
// credited. reason is recorded verbatim on the transition's metadata (design
// doc §9.4: "脱敏入事件" -- callers are responsible for sanitizing reason
// before it reaches here, since it flows into the booking's audit trail and
// emitted event). actor identifies who rejected this (MJ2, same attribution
// as ApproveReview); "" records no actor.
//
// Idempotent: calling it again once the booking is already failed (i.e. a
// prior RejectReview call already succeeded) is a no-op returning the
// current booking. Calling it on any other non-review status is
// core.ErrConflict.
func (o *Onchain) RejectReview(ctx context.Context, bookingUID, actor, reason string) (*core.Booking, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, err
	}
	booking, err := o.requireDepositBooking(ctx, bookingUID)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: reject review: %w", err)
	}
	switch booking.Status {
	case "failed":
		return booking, nil
	case "review":
		// proceed below
	default:
		return nil, fmt.Errorf("service: onchain: reject review: booking %s is %s, not review: %w", bookingUID, booking.Status, core.ErrConflict)
	}

	rejectMeta := map[string]string{rejectReasonMetaKey: reason}
	if actor != "" {
		rejectMeta[rejectedByMetaKey] = actor
	}
	if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
		BookingUID:     booking.UID,
		ToStatus:       "failed",
		ChannelRef:     booking.ChannelRef,
		Source:         onchainSource,
		Metadata:       rejectMeta,
		IdempotencyKey: depositTransitionKey(booking.UID, "failed"),
	}); err != nil {
		return nil, fmt.Errorf("service: onchain: reject review: %w", err)
	}
	o.log().Warn("service: onchain: deposit.review_rejected", "booking_uid", booking.UID, "reason", reason, "actor", actor)

	refreshed, err := o.deps.BookingReader.GetBooking(ctx, booking.UID)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: reject review: reload booking: %w", err)
	}
	return refreshed, nil
}

// ListReviews lists deposit bookings currently parked in review status
// (design doc §9.4: the `review` status is itself the review queue -- no
// dedicated table), oldest first, cursor-paginated. Backs the HTTP review
// queue endpoint (server.DepositReviewer).
func (o *Onchain) ListReviews(ctx context.Context, cursor string, limit int32) ([]core.Booking, string, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, "", err
	}
	depositUID, err := o.classes.resolve(ctx, o.deps.Classifications, presets.DepositClassificationCode)
	if err != nil {
		return nil, "", fmt.Errorf("service: onchain: list reviews: %w", err)
	}
	bookings, next, err := o.deps.BookingReader.ListBookings(ctx, core.BookingFilter{
		ClassificationUID: depositUID,
		Status:            "review",
		Cursor:            cursor,
		Limit:             int(limit),
	})
	if err != nil {
		return nil, "", fmt.Errorf("service: onchain: list reviews: %w", err)
	}
	return bookings, next, nil
}

// parseDepositMeta extracts the stable identity fields IngestDeposit records
// on every deposit booking's metadata. ok is false if any field is missing
// or malformed -- callers should log and skip rather than fail a whole
// recheck batch over one bad row.
func parseDepositMeta(m map[string]string) (chainID int64, txHash string, txLogSeq int32, blockNumber int64, ok bool) {
	chainIDStr, hasChain := m["chain_id"]
	txHash, hasTx := m["tx_hash"]
	txLogSeqStr, hasSeq := m["txlog_seq"]
	blockStr, hasBlock := m["block_number"]
	if !hasChain || !hasTx || !hasSeq || !hasBlock || txHash == "" {
		return 0, "", 0, 0, false
	}
	chainID, err1 := strconv.ParseInt(chainIDStr, 10, 64)
	txLogSeq64, err2 := strconv.ParseInt(txLogSeqStr, 10, 32)
	blockNumber, err3 := strconv.ParseInt(blockStr, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, "", 0, 0, false
	}
	return chainID, txHash, int32(txLogSeq64), blockNumber, true
}

// blockCache memoizes ChainReader.LatestBlock within a single recheck tick,
// so a batch touching many bookings on the same chain issues one RPC call
// per chain instead of one per booking. It also holds the registered-address
// set the confirmation-evidence re-read needs (see corroborateBeforeConfirm),
// for the same reason: one query per tick, not one per booking.
type blockCache struct {
	mu   sync.Mutex
	vals map[int64]int64

	addrsOnce sync.Once
	addrs     []string
	addrsErr  error
}

func newBlockCache() *blockCache { return &blockCache{vals: make(map[int64]int64)} }

// registeredAddresses returns every registered deposit address, once per
// tick. FetchDeposits filters by `to IN (...)`, so re-reading the chain for
// ONE booking still needs the set -- which is also what makes the re-read
// answer "is this transfer to a registered address at all".
func (o *Onchain) registeredAddresses(ctx context.Context, c *blockCache) ([]string, error) {
	c.addrsOnce.Do(func() {
		rows, err := o.deps.Registry.ListAddresses(ctx)
		if err != nil {
			c.addrsErr = err
			return
		}
		c.addrs = make([]string, len(rows))
		for i, a := range rows {
			c.addrs[i] = a.Address
		}
	})
	return c.addrs, c.addrsErr
}

func (o *Onchain) latestBlock(ctx context.Context, c *blockCache, chainID int64) (int64, error) {
	c.mu.Lock()
	if v, ok := c.vals[chainID]; ok {
		c.mu.Unlock()
		return v, nil
	}
	c.mu.Unlock()

	v, err := o.deps.Reader.LatestBlock(ctx, chainID)
	if err != nil {
		return 0, err
	}
	c.mu.Lock()
	c.vals[chainID] = v
	c.mu.Unlock()
	return v, nil
}

// --- watcher: forward scan ---

// RunWatchOnce runs a single forward-scan tick for chainID outside Run's
// ticker loop -- mirrors RunSweepOnce / RunPendingRecheckOnce, for an
// ops-triggered catch-up scan and for tests that need to assert the cursor
// semantics I-52/I-53 depend on without racing a ticker.
//
// Does NOT take the per-chain advisory lock Run's watch loop wraps this in
// (newWatchLockedJob), same caveat as RunSweepOnce: single-flight is a
// Run-loop property. Re-scanning a window is idempotent, so a concurrent
// manual scan costs RPC calls, not correctness.
func (o *Onchain) RunWatchOnce(ctx context.Context, chainID int64) error {
	if _, ok := o.chains[chainID]; !ok {
		return fmt.Errorf("service: onchain: run watch once: chain %d not configured: %w", chainID, core.ErrInvalidInput)
	}
	return o.scanChainOnce(ctx, chainID)
}

// RunReorgRecheckOnce runs a single deep-reorg recheck pass (the dead-letter
// backlog sample, open anomalies, then confirmed deposits inside the recheck
// window) outside Run's ticker loop -- mirrors RunSweepOnce /
// RunPendingRecheckOnce.
//
// Returns the pass's outcome (M-9), for the same reason
// RunPendingRecheckOnce does.
func (o *Onchain) RunReorgRecheckOnce(ctx context.Context) error {
	return o.recheckConfirmedDeposits(ctx)
}

// scanChainOnce advances chainID's forward scan by one window: read the
// cursor, scan [cursor+1, safe tip], ingest every sighting, and only then
// move the cursor.
//
// Two properties are load-bearing, both added in remediation of
// docs/audits/2026-09-02-deep-audit/onchain-money-path.md:
//
//   - I-52 (G-C1): the cursor advances only after every sighting in the
//     window has been ingested or durably dead-lettered. It used to advance
//     unconditionally while ingest failures got a single log line, and the
//     forward scan never looks back (`from` = cursor+1; the recheck loops
//     only revisit bookings that already exist, and registration rescans
//     only cover newly registered addresses) -- so one DB blip meant a real
//     deposit that no code path would ever see again. The registration
//     rescan path next door had had the correct semantics all along
//     (failure => do not advance), which is what made this a same-shape
//     sibling rather than a novel bug.
//   - I-53 (G-M2): the scan never crosses latest-Confirmations+1. Scanning
//     to the head marked blocks scanned that a reorg could still replace,
//     and any transfer that only exists in the replacement block was then
//     permanently invisible.
func (o *Onchain) scanChainOnce(ctx context.Context, chainID int64) error {
	cfg := o.chains[chainID]

	// Reported on EVERY tick, including the ones that return early below --
	// that is the whole point (M-8). ChainCursorLag can only be computed
	// once LatestBlock has answered, so the four early returns here (DB
	// down, RPC down, eth_getLogs rejected, ingest blocked) leave it frozen
	// at its last reading, which is indistinguishable from a healthy
	// watcher. This gauge grows through all of them, and through the nastier
	// case where every call succeeds but the provider's head has stopped
	// moving. Deferred so it reflects whatever the tick managed to observe.
	defer func() { o.metrics().ChainCursorAdvanceAge(chainID, o.cursorAdvanceAge(chainID)) }()

	cursor, err := o.deps.Cursors.GetCursor(ctx, chainID)
	from := int64(0)
	// scanned is where the cursor actually stands, kept separate from `from`
	// because the lookback below moves `from` backwards without moving the
	// cursor -- and lag must keep measuring the cursor, not the window.
	scanned := int64(-1)
	switch {
	case err == nil:
		from = cursor.LastScannedBlock + 1
		scanned = cursor.LastScannedBlock
		o.observeCursor(chainID, cursor.LastScannedBlock)
	case errors.Is(err, core.ErrNotFound):
		// Nothing to observe yet, but the age clock has to start somewhere:
		// a chain whose cursor row never appears is stalled, not idle.
		o.observeCursor(chainID, -1)
		// Never scanned: start from genesis. New chains are expected to be
		// configured with cursors seeded out-of-band if genesis scanning is
		// infeasible; this library has no opinion on that.
	default:
		return fmt.Errorf("get cursor: %w", err)
	}

	latest, err := o.deps.Reader.LatestBlock(ctx, chainID)
	if err != nil {
		return fmt.Errorf("latest block: %w", err)
	}
	// Report lag against the chain head, so a cursor held still by a
	// blocking ingest failure below shows up as a growing lag rather than
	// the flat, healthy-looking zero it used to report while silently
	// skipping deposits. Baseline is Confirmations, not 0 -- see
	// core.ChainConfig.Confirmations.
	reportLag := func(scanned int64) { o.metrics().ChainCursorLag(chainID, latest-scanned) }

	safeTip := latest - int64(confirmationDepth(cfg)) + 1

	// I-67: re-cover the last rescanLookback blocks below the safe tip on
	// every tick, whatever the cursor says. The cursor is the one value that
	// decides which on-chain money the ledger is ever told about, it lives in
	// a table ledger_app can write, and until migration 029 a single forged
	// advance was silent, permanent and invisible to every reconciliation
	// check (2026-09-03 independent review, onchain-ops C-1). Re-scanning is
	// idempotent (I-3), so this costs one bounded log query per tick and
	// turns "the skipped window is gone forever" into "the skipped window
	// comes back on the next tick, up to the lookback".
	//
	// It also un-wedges the shape the reviewer measured. Setting the cursor
	// far past the chain head used to make `safeTip < from` true forever, so
	// the scanner did nothing at all -- not even for blocks it had never
	// seen. With the lookback the tick still scans, so new deposits keep
	// being ingested while an operator rewinds the cursor
	// (ledger_rewind_chain_cursor, migration 029).
	if o.rescanLookback > 0 {
		if lookbackFrom := safeTip - o.rescanLookback + 1; lookbackFrom < from {
			if lookbackFrom < 0 {
				lookbackFrom = 0
			}
			from = lookbackFrom
		}
	}

	// A cursor ahead of the chain cannot be produced by this code: I-53 keeps
	// every write at or below the safe tip. Never silent
	// (working-agreements.md §3) -- the whole failure mode being defended
	// against here is one that leaves no other trace.
	if scanned > latest {
		o.log().Error("service: onchain: watcher: chain cursor is ahead of the chain head, which this scanner cannot produce -- treat as tampering and rewind it (ledger_rewind_chain_cursor); until then only the lookback window is being scanned",
			"chain_id", chainID, "last_scanned_block", scanned, "latest_block", latest)
	}

	if safeTip < from {
		reportLag(scanned)
		return nil
	}
	to := safeTip
	if to-from+1 > o.maxBlocksPerScan {
		to = from + o.maxBlocksPerScan - 1
	}

	addrRows, err := o.deps.Registry.ListAddresses(ctx)
	if err != nil {
		return fmt.Errorf("list addresses: %w", err)
	}
	if len(addrRows) == 0 {
		if err := o.deps.Cursors.SetCursor(ctx, chainID, to); err != nil {
			return fmt.Errorf("set cursor: %w", err)
		}
		o.observeCursor(chainID, to)
		reportLag(max(scanned, to))
		return nil
	}
	addrs := make([]string, len(addrRows))
	for i, a := range addrRows {
		addrs[i] = a.Address
	}

	sightings, err := o.deps.Reader.FetchDeposits(ctx, chainID, from, to, addrs)
	if err != nil {
		return fmt.Errorf("fetch deposits: %w", err)
	}

	var blocked []core.DepositSighting
	var firstErr error
	for _, s := range sightings {
		if _, err := o.IngestDeposit(ctx, s); err != nil {
			if permanentIngestFailure(err) {
				// Deterministic: this exact sighting will fail identically
				// on every retry (a payload conflict on an existing key, a
				// currency that is not registered, an amount the currency's
				// exponent cannot represent). Record it where an operator
				// can find it and let the window close -- holding the cursor
				// for it would convert one unbookable deposit into "this
				// chain ingests nothing, ever again". IngestDeposit already
				// dead-letters the ErrConflict case itself; this covers the
				// rest.
				o.recordIngestDeadLetter(ctx, s, err)
				o.log().Error("service: onchain: watcher: ingest permanently rejected, dead-lettered and skipped",
					"chain_id", chainID, "tx_hash", s.TxHash, "txlog_seq", s.TxLogSeq, "error", err)
				continue
			}
			// Anything else (DB unavailable, context cancelled, an
			// unclassified error) may well succeed on the next tick. Keep
			// the cursor where it is so the whole window is re-scanned --
			// IngestDeposit is idempotent, so re-scanning is free of
			// consequence, while advancing is not.
			blocked = append(blocked, s)
			if firstErr == nil {
				firstErr = err
			}
			o.log().Error("service: onchain: watcher: ingest failed, holding cursor",
				"chain_id", chainID, "tx_hash", s.TxHash, "txlog_seq", s.TxLogSeq, "error", err)
		}
	}
	if len(blocked) > 0 {
		o.escalateWatcherStall(ctx, chainID, from, to, blocked)
		reportLag(scanned)
		return fmt.Errorf("service: onchain: watcher: %d of %d sightings in [%d,%d] on chain %d could not be ingested, cursor left at %d: %w",
			len(blocked), len(sightings), from, to, chainID, from-1, firstErr)
	}

	if err := o.deps.Cursors.SetCursor(ctx, chainID, to); err != nil {
		return fmt.Errorf("set cursor: %w", err)
	}
	o.observeCursor(chainID, to)
	o.clearScanFailures(chainID)
	// SetCursor is monotonic, so a lookback tick that re-scanned below the
	// cursor leaves it where it was; report the higher of the two rather
	// than pretending the chain went backwards.
	reportLag(max(scanned, to))
	return nil
}

// confirmationDepth is the rollback depth the forward scan keeps between its
// upper bound and the chain head. Confirmations is the consumer's own
// statement of how deep a reorg it is willing to be surprised by
// (core.ChainConfig.Confirmations); anything below 1 is normalized to 1,
// which means "the head block is scannable" -- the pre-G-M2 behavior, kept
// available for chains with instant finality.
func confirmationDepth(cfg core.ChainConfig) int32 {
	if cfg.Confirmations < 1 {
		return 1
	}
	return cfg.Confirmations
}

// permanentIngestFailure reports whether err means "this sighting can never
// be ingested as-is", as opposed to "try again later".
//
// core.IsRetryable is the ledger's single classification of that question,
// and its default matters here: an error matching no known sentinel counts
// as retryable, so an unclassified failure holds the cursor rather than
// being written off as unbookable. Deterministic, input-shaped outcomes
// (ErrConflict on an existing key, an unregistered currency's ErrNotFound,
// ErrPrecisionExceeded from a token with more decimals than the currency's
// exponent) reproduce identically on every retry, so retrying is not a
// recovery strategy for them -- a human changing the configuration is.
func permanentIngestFailure(err error) bool {
	return !core.IsRetryable(err)
}

// Dead-letter reasons. A BOUNDED classification of why a sighting was
// refused, for core.Metrics.DeadLetterIngestDeadLettered's `reason` label --
// deliberately NOT the error text, which is free-form (it goes on the row,
// where cardinality does not matter). Each maps to a triage path in
// docs/RUNBOOK.md §18.
const (
	// deadLetterReasonPayloadConflict: an existing booking already holds this
	// sighting's idempotency key with a DIFFERENT payload. Design doc §6
	// calls this what it is -- a normalization bug -- so the row is evidence
	// of a defect on the producing side, not of a chain event.
	deadLetterReasonPayloadConflict = "payload_conflict"
	// deadLetterReasonCurrencyUnregistered: the token's configured
	// CurrencyCode names no currency in this ledger. Configuration, fixable,
	// replayable.
	deadLetterReasonCurrencyUnregistered = "currency_unregistered"
	// deadLetterReasonPrecisionExceeded: the amount has more decimals than
	// the currency's exponent can represent. See validateTokenPrecision --
	// under a validated composition root this is refused at startup, so
	// reaching it at runtime means a currency's exponent changed under a
	// running deployment, or Run() was never called.
	deadLetterReasonPrecisionExceeded = "precision_exceeded"
	// deadLetterReasonAccountUnavailable / deadLetterReasonPeriodClosed:
	// states that pass and can therefore self-heal. The booking is created
	// before the journal is attempted, so these normally surface on a
	// booking the recheck loop keeps retrying rather than here; a row with
	// this reason is usually noise, and `booked` on it will be true.
	deadLetterReasonAccountUnavailable = "account_unavailable"
	deadLetterReasonPeriodClosed       = "period_closed"
	// deadLetterReasonInvalidInput: the sighting itself, or the state it
	// asks for, is malformed. Not replayable without fixing the producer.
	deadLetterReasonInvalidInput = "invalid_input"
	// deadLetterReasonIdentityAlreadyBooked: another booking already claims
	// this transfer, so the honest ingestion path could not create its own
	// (migration 032). Unlike every other reason here this one is not about
	// the sighting being wrong -- the deposit is real and unbooked, and the
	// row that is in the way came from somewhere other than this path.
	// docs/RUNBOOK.md section 18 has the triage.
	deadLetterReasonIdentityAlreadyBooked = "identity_already_booked"
	// deadLetterReasonWatcherWedged: not a verdict about this sighting at
	// all -- the chain's scan has been failing for watcherStallAlertAfter
	// consecutive ticks and this is one of the sightings in the way. The
	// cursor has NOT moved past it (escalateWatcherStall's doc comment), so
	// it will be re-ingested by itself once the underlying failure clears.
	deadLetterReasonWatcherWedged = "watcher_wedged"
	// deadLetterReasonUnclassified: an error matching no known sentinel.
	// core.IsRetryable defaults such errors to retryable, so reaching this
	// label means something classified it as permanent by another route --
	// worth reading the row's reason text.
	deadLetterReasonUnclassified = "unclassified"
)

// errWatcherWedged marks the synthetic cause escalateWatcherStall attaches to
// the sightings a wedged chain is stuck behind, so deadLetterReason can tell
// them apart from a verdict about the sighting itself by errors.Is rather
// than by matching on message text.
var errWatcherWedged = errors.New("watcher wedged")

// deadLetterReason classifies cause into the bounded metric label set above.
// The order matters where an error could match twice; each case is a
// different on-call action, which is the whole point of the label.
func deadLetterReason(cause error) string {
	switch {
	case errors.Is(cause, errWatcherWedged):
		return deadLetterReasonWatcherWedged
	case errors.Is(cause, errDepositIdentityTaken):
		// Checked before ErrConflict: an identity conflict wraps the
		// ErrConflict it came from, and the two are different incidents.
		return deadLetterReasonIdentityAlreadyBooked
	case errors.Is(cause, core.ErrConflict), errors.Is(cause, core.ErrDuplicateJournal):
		return deadLetterReasonPayloadConflict
	case errors.Is(cause, core.ErrPrecisionExceeded):
		return deadLetterReasonPrecisionExceeded
	case errors.Is(cause, core.ErrAccountFrozen), errors.Is(cause, core.ErrAccountClosed):
		return deadLetterReasonAccountUnavailable
	case errors.Is(cause, core.ErrPeriodClosed):
		return deadLetterReasonPeriodClosed
	case errors.Is(cause, core.ErrNotFound):
		return deadLetterReasonCurrencyUnregistered
	case errors.Is(cause, core.ErrInvalidInput), errors.Is(cause, core.ErrInvalidTransition),
		errors.Is(cause, core.ErrUnbalancedJournal):
		return deadLetterReasonInvalidInput
	default:
		return deadLetterReasonUnclassified
	}
}

// recordIngestDeadLetter writes sighting to the dead-letter store, counts it,
// and logs (never swallows) a failure to do so.
//
// The counter is the load-bearing half (C-2): a dead letter means a real,
// on-chain, already-confirmed transfer to a registered address that this
// ledger has decided never to book, and until this call existed its only
// signals were the row -- which nothing read -- and an Error log line that
// lands in core.NopLogger() unless the consumer injected a logger. The row is
// still the only durable trace, so losing it silently would reopen the exact
// hole G-C1 closes; the counter is what makes anyone look.
func (o *Onchain) recordIngestDeadLetter(ctx context.Context, s core.DepositSighting, cause error) {
	key := depositIdempotencyKey(s.ChainID, strings.ToLower(s.TxHash), s.TxLogSeq)
	o.metrics().DepositIngestDeadLettered(s.ChainID, deadLetterReason(cause))
	if err := o.deps.DeadLetters.RecordDeadLetter(ctx, s, key, cause.Error()); err != nil {
		o.log().Error("service: onchain: watcher: record dead letter failed",
			"chain_id", s.ChainID, "tx_hash", s.TxHash, "idempotency_key", key, "error", err)
	}
}

// ListDeadLetters returns a page of dead letters, newest first (see
// core.IngestDeadLetter). Exposed on Onchain, rather than leaving consumers
// to reach for the store, so the HTTP layer's optional crypto-deposit
// surface has one thing to be handed -- the same shape ListReviews /
// ApproveReview / RejectReview already have.
func (o *Onchain) ListDeadLetters(ctx context.Context, cursor string, limit int32) ([]core.IngestDeadLetter, string, error) {
	if o.deps.DeadLetters == nil {
		return nil, "", fmt.Errorf("service: onchain: list dead letters: no DeadLetterRecorder wired: %w", core.ErrInvalidInput)
	}
	letters, next, err := o.deps.DeadLetters.ListDeadLetters(ctx, cursor, limit)
	if err != nil {
		return nil, "", fmt.Errorf("service: onchain: list dead letters: %w", err)
	}
	return letters, next, nil
}

// ReplayDeadLetter re-drives one dead-lettered deposit sighting through the
// real ingestion path (IngestDeposit), after an operator has fixed whatever
// made it unbookable -- a missing currency registered, a currency's exponent
// corrected, a token added back to CreditTokens.
//
// This is the recovery path the dead-letter table had no way to offer
// (C-2). Nothing else can drive one of these sightings again: no booking was
// ever created, so the recheck loops cannot see it; the cursor is past its
// block, so no forward scan will; and registration rescans only cover newly
// registered addresses. Everything a replay needs is on the row.
//
// Idempotent by construction, not by bookkeeping: IngestDeposit derives the
// same deposit-{chain}-{tx}-{seq} key it always would, so replaying a dead
// letter whose deposit has since been booked -- by an earlier replay, or
// because the cause self-healed -- resolves to that same booking and posts
// nothing new. The dead-letter row itself is never mutated; whether it still
// needs attention is recomputed from bookings on every read
// (core.IngestDeadLetter.Booked).
//
// Requires the full ingestion wiring, which means the consumer's composition
// root: the chain set (a token's currency code and its ceilings live in Go
// config, not in the database) is not reachable from a tool holding only
// DATABASE_URL. `ledger-cli dead-letters` therefore lists and shows, and
// calls this through the process that owns the config.
func (o *Onchain) ReplayDeadLetter(ctx context.Context, uid string) (*core.Booking, error) {
	if err := o.deps.validateCore(); err != nil {
		return nil, err
	}
	dl, err := o.deps.DeadLetters.GetDeadLetter(ctx, uid)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: replay dead letter %s: %w", uid, err)
	}
	booking, err := o.IngestDeposit(ctx, dl.Sighting)
	if err != nil {
		return nil, fmt.Errorf("service: onchain: replay dead letter %s (recorded reason: %s): %w", uid, dl.Reason, err)
	}
	if booking == nil {
		// IngestDeposit answers (nil, nil) for a sighting this ledger has no
		// business booking: an unregistered address, or a token no longer in
		// CreditTokens. On the watcher path that is correctly a no-op; for a
		// replay an operator explicitly asked for, "nothing happened" must
		// not read as success (working-agreements §3).
		return nil, fmt.Errorf("service: onchain: replay dead letter %s: this ledger has nothing to book for that sighting -- its address is not registered, or its token is not in chain %d's CreditTokens: %w",
			uid, dl.Sighting.ChainID, core.ErrInvalidInput)
	}
	o.log().Warn("service: onchain: deposit.dead_letter_replayed",
		"dead_letter_uid", uid, "booking_uid", booking.UID, "status", booking.Status,
		"chain_id", dl.Sighting.ChainID, "tx_hash", dl.Sighting.TxHash, "recorded_reason", dl.Reason)
	return booking, nil
}

// RunDeadLetterBacklogSampleOnce samples the dead-letter backlog gauge once,
// outside Run's ticker loop -- mirrors RunWatchOnce / RunSweepOnce /
// RunPendingRecheckOnce / RunReorgRecheckOnce, for an ops-triggered reading
// and for tests.
func (o *Onchain) RunDeadLetterBacklogSampleOnce(ctx context.Context) error {
	return o.sampleDeadLetterBacklog(ctx)
}

// sampleDeadLetterBacklog reports the dead-letter queue's depth and the age
// of its oldest still-unbooked row (core.Metrics.DeadLetterBacklog).
//
// Its own job, on purpose. It used to ride the deep-reorg recheck tick --
// which only runs when a ChainReader is configured, so a webhook-only
// deployment (push ingestion, no watcher: a supported configuration, see
// Run) had no backlog signal at all, on the very path most likely to
// dead-letter something (2026-09-03 re-check, onchain-ops). A dead letter is
// created by IngestDeposit, which every deployment calls; the gauge that
// says how many are outstanding must not depend on a component some of them
// do not run.
func (o *Onchain) sampleDeadLetterBacklog(ctx context.Context) error {
	if o.deps.DeadLetters == nil {
		// Run refuses to start without one (validateCore); reaching here
		// means a direct NewOnchain caller drove this loop by hand.
		return nil
	}
	count, oldest, err := o.deps.DeadLetters.CountUnbookedDeadLetters(ctx)
	if err != nil {
		return fmt.Errorf("sample dead letter backlog: %w", err)
	}
	age := time.Duration(0)
	if !oldest.IsZero() {
		age = time.Since(oldest)
	}
	o.metrics().DeadLetterBacklog(count, age)
	return nil
}

// escalateWatcherStall turns a run of blocking scan failures into an
// actionable signal: after watcherStallAlertAfter consecutive failed ticks on
// one chain, every sighting still in the way is dead-lettered (so an
// operator can see exactly which transfers the chain is wedged on, by
// idempotency key) and a wedged-watcher error is logged. The cursor still
// does not move -- escalating is about visibility, not about giving up on
// the deposits.
func (o *Onchain) escalateWatcherStall(ctx context.Context, chainID, from, to int64, blocked []core.DepositSighting) {
	o.scanFailureMu.Lock()
	o.scanFailures[chainID]++
	failures := o.scanFailures[chainID]
	o.scanFailureMu.Unlock()

	if failures < o.watcherStallAlertAfter {
		return
	}
	o.log().Error("service: onchain: watcher: wedged -- cursor has not advanced for consecutive ticks",
		"chain_id", chainID, "consecutive_failed_ticks", failures,
		"window_from", from, "window_to", to, "blocked_sightings", len(blocked))
	for _, s := range blocked {
		o.recordIngestDeadLetter(ctx, s, fmt.Errorf("%w on chain %d for %d consecutive ticks: ingest keeps failing for this sighting", errWatcherWedged, chainID, failures))
	}
}

// observeCursor records that chainID's forward-scan cursor is at block, and
// restarts that chain's advance clock if this is the first time this process
// has seen it that high. A value that is not higher than the last one seen
// is not progress and deliberately does not reset the clock.
func (o *Onchain) observeCursor(chainID, block int64) {
	o.cursorMu.Lock()
	defer o.cursorMu.Unlock()
	if o.cursorSeen == nil {
		// NewOnchain always makes this map; a zero-valued Onchain (tests
		// that construct the struct directly) must not panic the watcher.
		o.cursorSeen = make(map[int64]cursorObservation)
	}
	prev, seen := o.cursorSeen[chainID]
	if !seen || block > prev.block {
		o.cursorSeen[chainID] = cursorObservation{block: block, at: time.Now()}
	}
}

// cursorAdvanceAge returns how long it has been since observeCursor last saw
// chainID's cursor advance. The first call for a chain starts the clock at
// now rather than at the zero time, so a freshly started process reports 0
// instead of "58 years behind".
func (o *Onchain) cursorAdvanceAge(chainID int64) time.Duration {
	o.cursorMu.Lock()
	defer o.cursorMu.Unlock()
	if o.cursorSeen == nil {
		o.cursorSeen = make(map[int64]cursorObservation)
	}
	obs, seen := o.cursorSeen[chainID]
	if !seen {
		o.cursorSeen[chainID] = cursorObservation{block: -1, at: time.Now()}
		return 0
	}
	return time.Since(obs.at)
}

func (o *Onchain) clearScanFailures(chainID int64) {
	o.scanFailureMu.Lock()
	defer o.scanFailureMu.Unlock()
	delete(o.scanFailures, chainID)
}

// --- pending/confirming recheck + shallow reorg ---

// RunPendingRecheckOnce runs a single pending/confirming recheck pass outside
// Run's ticker loop -- mirrors RunSweepOnce / RunWatchOnce, useful for an
// ops-triggered manual recheck and for tests that need to exercise the
// recheck path directly against a fake ChainReader without waiting on
// recheckInterval.
//
// Returns the pass's outcome (M-9). It used to return nothing, which made
// an ops-triggered recheck that failed indistinguishable from one that found
// nothing to do -- and, since the library's default logger is
// core.NopLogger(), often completely silent.
func (o *Onchain) RunPendingRecheckOnce(ctx context.Context) error {
	return o.recheckPendingDeposits(ctx)
}

// recheckPendingDeposits advances every pending/confirming deposit booking it
// can, and reports whether the pass was clean.
//
// Every per-booking failure is aggregated rather than returned early: one
// booking whose journal cannot post (a frozen account, a closed period) must
// not stop the loop that credits everyone else. But it must not be invisible
// either -- this loop is the one that actually credits pull-path deposits,
// and before M-9 its every error went to a logger that is NopLogger() by
// default, with no metric of any kind.
func (o *Onchain) recheckPendingDeposits(ctx context.Context) error {
	depositUID, err := o.classes.resolve(ctx, o.deps.Classifications, presets.DepositClassificationCode)
	if err != nil {
		o.log().Error("service: onchain: recheck: resolve deposit classification failed", "error", err)
		return fmt.Errorf("recheck: resolve deposit classification: %w", err)
	}
	cache := newBlockCache()
	var errs []error
	for _, status := range []core.Status{"pending", "confirming"} {
		cursor := ""
		for {
			bookings, next, err := o.deps.BookingReader.ListBookings(ctx, core.BookingFilter{
				ClassificationUID: depositUID,
				Status:            string(status),
				Cursor:            cursor,
				Limit:             200,
			})
			if err != nil {
				o.log().Error("service: onchain: recheck: list bookings failed", "status", status, "error", err)
				errs = append(errs, fmt.Errorf("recheck: list %s bookings: %w", status, err))
				break
			}
			for i := range bookings {
				if err := o.recheckOneDeposit(ctx, cache, &bookings[i]); err != nil {
					errs = append(errs, err)
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
	}
	return errors.Join(errs...)
}

// recheckOneDeposit advances one pending/confirming deposit booking. A nil
// error means "this booking is in the state it should be in", which includes
// the cases where there is nothing to do yet; the two Warn-and-skip branches
// below are deliberately NOT errors -- they describe a booking that will
// never progress no matter how often this runs, so counting them as failed
// ticks would pin the job's failure signal to ON and drown the transient
// failures it exists to surface.
func (o *Onchain) recheckOneDeposit(ctx context.Context, cache *blockCache, b *core.Booking) error {
	chainID, txHash, txLogSeq, blockNumber, ok := parseDepositMeta(b.Metadata)
	if !ok {
		o.log().Warn("service: onchain: recheck: deposit booking missing identity metadata, skipping", "booking_uid", b.UID)
		return nil
	}
	cfg, ok := o.chains[chainID]
	if !ok {
		// Sibling of G-M6, found by its shape: a chain dropped from the
		// config leaves its in-flight deposits un-rechecked forever, and
		// this used to be a bare return with no signal at all -- the
		// booking simply stopped progressing.
		o.log().Warn("service: onchain: recheck: deposit booking is on an unconfigured chain, it will not progress until the chain is configured again",
			"booking_uid", b.UID, "chain_id", chainID, "status", b.Status)
		return nil
	}
	latest, err := o.latestBlock(ctx, cache, chainID)
	if err != nil {
		o.log().Error("service: onchain: recheck: latest block failed", "chain_id", chainID, "error", err)
		return fmt.Errorf("recheck booking %s: latest block on chain %d: %w", b.UID, chainID, err)
	}
	confirmations := latest - blockNumber + 1
	if confirmations < 0 {
		confirmations = 0
	}

	if int32(confirmations) < cfg.Confirmations {
		included, err := o.deps.Reader.TxIncluded(ctx, chainID, txHash)
		if err != nil {
			o.log().Error("service: onchain: recheck: tx included check failed", "chain_id", chainID, "tx_hash", txHash, "error", err)
			return fmt.Errorf("recheck booking %s: tx included on chain %d: %w", b.UID, chainID, err)
		}
		if !included {
			// Shallow reorg: the tx appears to have vanished before reaching
			// the confirmation threshold. Requires shallowReorgMisses
			// CONSECUTIVE observations before acting (G-M1): the transition
			// below is irreversible (failed is terminal, and every future
			// sighting of the same transfer resolves back to this booking
			// via its idempotency key), while a single false negative is
			// cheap to produce -- TxIncluded returns false for any node that
			// has not caught up, and this branch only runs in the window
			// where nodes are least likely to agree. See
			// WithShallowReorgMisses.
			misses := o.recordShallowMiss(b.UID)
			if misses < o.shallowReorgMisses {
				o.log().Warn("service: onchain: recheck: deposit tx not found on chain, waiting for corroboration",
					"booking_uid", b.UID, "chain_id", chainID, "tx_hash", txHash,
					"consecutive_misses", misses, "threshold", o.shallowReorgMisses)
				return nil
			}
			// No journal was ever posted for this booking, so a plain failed
			// transition is sufficient for the ledger (design doc §6) -- but
			// it IS a permanent, automatic refusal of a deposit that may well
			// be real, so it also opens an anomaly row an operator has to
			// close out (core.ReorgKindShallowReorgFailed).
			if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
				BookingUID:     b.UID,
				ToStatus:       "failed",
				ChannelRef:     depositChannelRef(txHash, txLogSeq),
				Source:         onchainSource,
				IdempotencyKey: depositTransitionKey(b.UID, "failed"),
			}); err != nil {
				o.log().Error("service: onchain: recheck: transition to failed failed", "booking_uid", b.UID, "error", err)
				return fmt.Errorf("recheck booking %s: transition to failed: %w", b.UID, err)
			}
			o.clearShallowMiss(b.UID)
			o.log().Error("service: onchain: deposit.shallow_reorg_failed",
				"booking_uid", b.UID, "chain_id", chainID, "tx_hash", txHash,
				"consecutive_misses", misses, "amount", b.Amount.String())
			o.metrics().DepositReorgDetected(chainID)
			o.recordReorgAnomaly(ctx, core.ReorgKindShallowReorgFailed, b.UID, chainID, txHash, "")
			return nil
		}
		// On chain after all: the miss streak (if any) was noise.
		o.clearShallowMiss(b.UID)
		return nil
	}
	o.clearShallowMiss(b.UID)

	// The booking has reached its confirmation threshold -- ON PAPER. Ask
	// the chain before acting on that (money-out C-2): everything from here
	// on is irreversible, and every input to the arithmetic above came from
	// the row itself.
	evidence, detail := o.corroborateBeforeConfirm(ctx, cache, b, chainID, txHash, txLogSeq, blockNumber)
	switch evidence {
	case evidenceUnavailable:
		o.log().Error("service: onchain: recheck: cannot corroborate deposit against the chain, not crediting",
			"booking_uid", b.UID, "chain_id", chainID, "tx_hash", txHash, "detail", detail)
		return fmt.Errorf("recheck booking %s: corroborate before confirm: %s: %w", b.UID, detail, core.ErrTransient)
	case evidenceContradicted:
		misses := o.recordEvidenceMiss(b.UID)
		if misses < o.confirmEvidenceMisses {
			// Not credited, not condemned. One answer from one endpoint is
			// not evidence in either direction (I-69).
			o.log().Warn("service: onchain: recheck: the chain does not corroborate this deposit, waiting for corroboration",
				"booking_uid", b.UID, "chain_id", chainID, "tx_hash", txHash, "detail", detail,
				"consecutive_misses", misses, "threshold", o.confirmEvidenceMisses)
			return nil
		}
		o.log().Error("service: onchain: deposit.onchain_unverified: the chain does not corroborate this deposit -- parking it for human review instead of crediting it",
			"booking_uid", b.UID, "chain_id", chainID, "tx_hash", txHash, "txlog_seq", txLogSeq,
			"amount", b.Amount.String(), "account_holder", b.AccountHolder,
			"detail", detail, "consecutive_misses", misses)
		// One reference for both steps of the walk to review, and never the
		// log's own: see the comment on the transition below (N-2). It is
		// unique per booking, so two forgeries claiming the same log do not
		// collide with each other either.
		unverifiedRef := depositChannelRef(txHash, txLogSeq) + "#unverified-" + b.UID
		if b.Status == "pending" {
			// `review` is only reachable from `confirming`
			// (presets.DepositLifecycle), and a booking can arrive here
			// still in `pending` -- the honest way (this process crashed
			// between CreateBooking and its first transition) or the
			// interesting way (an appended row, which migration 029's
			// INSERT guard constrains to the lifecycle's INITIAL status and
			// therefore to exactly this shape). Advance it one step first:
			// it HAS met its confirmation threshold on paper, which is all
			// `confirming` claims; what it has failed to do is convince the
			// chain. Same idempotency key advanceConfirmation would use, so
			// a later honest advance is a no-op rather than a conflict.
			if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
				BookingUID: b.UID,
				ToStatus:   "confirming",
				// NOT depositChannelRef(txHash, txLogSeq) (N-2): the most
				// natural forgery references a transfer some OTHER booking
				// legitimately holds, and that ref is UNIQUE per channel
				// (uq_bookings_channel_ref). Claiming it here made this
				// transition fail, so routeToReview was never reached: the
				// booking sat in `pending` forever, review_reason never
				// landed, the metric never fired, and the only trace was one
				// Error line per tick -- while I-69 promises "a queue an
				// operator works, not a log line". This booking is on its
				// way to review precisely BECAUSE its claim on that log was
				// not corroborated, so it must not be given the log's
				// reference on the way there.
				ChannelRef:     unverifiedRef,
				Source:         onchainSource,
				IdempotencyKey: depositTransitionKey(b.UID, "confirming"),
			}); err != nil {
				return fmt.Errorf("recheck booking %s: advance uncorroborated deposit to confirming before review: %w", b.UID, err)
			}
			b.Status = "confirming"
		}
		// routeToReview writes the ChannelRef too, so it takes the same
		// non-colliding reference -- otherwise the review transition fails
		// where the confirming one just succeeded, and the booking is stuck
		// one step further along with the same silence (N-2).
		if _, err := o.routeToReview(ctx, b, unverifiedRef, reviewReasonOnchainUnverified); err != nil {
			return fmt.Errorf("recheck booking %s: route uncorroborated deposit to review: %w", b.UID, err)
		}
		o.clearEvidenceMiss(b.UID)
		return nil
	}
	o.clearEvidenceMiss(b.UID)

	if _, err := o.advanceConfirmation(ctx, b, int32(confirmations), depositChannelRef(txHash, txLogSeq), cfg); err != nil {
		o.log().Error("service: onchain: recheck: advance confirmation failed", "booking_uid", b.UID, "error", err)
		return fmt.Errorf("recheck booking %s: advance confirmation: %w", b.UID, err)
	}
	return nil
}

// recordShallowMiss increments booking uid's consecutive "tx not on chain"
// count and returns the new value (G-M1). In-memory only, and deliberately
// so: a restart resetting the count can only DELAY the irreversible failed
// transition, never cause one earlier than the threshold allows.
func (o *Onchain) recordShallowMiss(bookingUID string) int32 {
	o.shallowMissMu.Lock()
	defer o.shallowMissMu.Unlock()
	o.shallowMiss[bookingUID]++
	return o.shallowMiss[bookingUID]
}

// clearShallowMiss resets booking uid's miss streak -- the threshold counts
// CONSECUTIVE misses, so any observation of the tx on chain (or the booking
// leaving the pre-threshold window) starts the count over.
func (o *Onchain) clearShallowMiss(bookingUID string) {
	o.shallowMissMu.Lock()
	defer o.shallowMissMu.Unlock()
	delete(o.shallowMiss, bookingUID)
}

// depositEvidence is what the chain says about a booking the recheck loop is
// about to credit.
type depositEvidence int

const (
	// evidenceUnavailable: the chain could not be asked (RPC error, DB
	// error). Never a verdict -- the booking stays where it is and the tick
	// reports a failure.
	evidenceUnavailable depositEvidence = iota
	// evidenceCorroborated: a log in the named block carries this booking's
	// tx hash, log position, token, amount and a recipient registered to
	// this booking's holder.
	evidenceCorroborated
	// evidenceContradicted: the chain has no such transfer, or it does not
	// say what the booking says.
	evidenceContradicted
)

// corroborateBeforeConfirm re-reads the chain for the booking that is about
// to be credited and answers whether the chain agrees with it.
//
// This exists because a booking row is not evidence (money-out C-2,
// docs/audits/2026-09-03-independent-review/money-out.md). The recheck loop
// used to compute `confirmations = latest - metadata.block_number + 1` and,
// if that cleared the threshold, credit `bookings.amount` -- consulting the
// chain ONLY on the other branch, when the booking was still below the
// threshold. So a single INSERT with `status='confirming'` and
// `block_number=1`, which `ledger_app` is allowed to make and which no
// BEFORE UPDATE guard covers, was signed out by the honest recheck job into
// a real credit against a transaction that never existed. Every control the
// deposit path had was doing its job and none of them was looking at this:
// I-21's trust boundary covers the SIGHTING's provenance, I-25's immutable
// columns are UPDATE semantics, I-3's idempotency guarantees uniqueness of a
// key rather than that the key names a real chain event, and P5 faithfully
// signed the amount the row claimed.
//
// The re-read is deliberately of the PRIMARY source, not the optional
// second one (OnchainDeps.DepositConfirmer): a fence that only exists when a
// consumer opted into a second RPC provider would leave the factory default
// -- which the audit measured as vulnerable -- exactly as it was. Where a
// DepositConfirmer IS configured, reviewGate's reconciliation still runs
// afterwards and remains the stronger check.
//
// Cost: one TxIncluded plus one single-block FetchDeposits per booking, at
// the moment it would be credited -- once per booking in practice, since it
// leaves `confirming` on that same tick either way.
func (o *Onchain) corroborateBeforeConfirm(ctx context.Context, cache *blockCache, b *core.Booking, chainID int64, txHash string, txLogSeq int32, blockNumber int64) (depositEvidence, string) {
	// Asked first, because it is the ledger's OWN fact and costs no RPC: has
	// this transfer already been booked by somebody else?
	//
	// Everything below this point answers "is this log on the chain, and does
	// it say what the booking says" -- and a faithful COPY of a real booking
	// passes all of it, which is exactly what money-out N-1 did: one real
	// deposit of 50, three appended duplicates of it, all four credited,
	// solvency and reconciliation green throughout because both sides of the
	// equation grew together. The chain cannot answer "how many times have
	// you already counted this?"; only we can (I-71).
	if siblings, err := o.deps.BookingReader.BookingsForDepositIdentity(ctx, chainID, txHash, txLogSeq); err != nil {
		return evidenceUnavailable, fmt.Sprintf("look up bookings for %s#%d failed: %v", txHash, txLogSeq, err)
	} else {
		for _, other := range siblings {
			if other.UID == b.UID {
				continue
			}
			// Any other booking on the same log, in any state. A confirmed
			// one has already moved the money; a pending or review one has
			// not yet, but two bookings for one transfer is a claim the
			// chain cannot support either way, and whichever of them is
			// genuine, deciding that here would be guessing.
			credited := ""
			if other.JournalUID != "" {
				credited = fmt.Sprintf(", already credited by journal %s", other.JournalUID)
			}
			return evidenceContradicted, fmt.Sprintf("booking %s (status %s%s) already holds transfer %s#%d -- one on-chain log may be booked once",
				other.UID, other.Status, credited, txHash, txLogSeq)
		}
	}

	included, err := o.deps.Reader.TxIncluded(ctx, chainID, txHash)
	if err != nil {
		return evidenceUnavailable, fmt.Sprintf("tx inclusion check failed: %v", err)
	}
	if !included {
		return evidenceContradicted, "the transaction is not on chain"
	}

	addrs, err := o.registeredAddresses(ctx, cache)
	if err != nil {
		return evidenceUnavailable, fmt.Sprintf("list registered addresses failed: %v", err)
	}
	if len(addrs) == 0 {
		// No registered address can have received anything, so no log could
		// corroborate this booking -- but "the registry is empty" is a
		// statement about our own state, not about the chain. Fail closed
		// without calling it a contradiction.
		return evidenceUnavailable, "no registered deposit addresses to re-read the chain against"
	}
	sightings, err := o.deps.Reader.FetchDeposits(ctx, chainID, blockNumber, blockNumber, addrs)
	if err != nil {
		return evidenceUnavailable, fmt.Sprintf("re-read of block %d failed: %v", blockNumber, err)
	}

	wantToken := strings.ToLower(b.Metadata["token"])
	for _, s := range sightings {
		if !strings.EqualFold(s.TxHash, txHash) || s.TxLogSeq != txLogSeq {
			continue
		}
		if strings.ToLower(s.Token) != wantToken {
			return evidenceContradicted, fmt.Sprintf("the log at %s#%d is token %s, the booking claims %s", txHash, txLogSeq, strings.ToLower(s.Token), wantToken)
		}
		// The credit lands in b.CurrencyUID, so the token the chain moved
		// must be the one configured for that currency -- the binding
		// IngestDeposit applies when it builds a booking, re-applied here
		// for bookings it did not build (POST /bookings, a Transition
		// metadata merge). Without it a transfer of a cheap credit token
		// corroborated a credit in any other currency. A token no longer in
		// CreditTokens is left to reviewGate, which parks it.
		if tc, configured := o.chains[chainID].CreditTokens[wantToken]; configured {
			tokenCurrencyUID, err := o.currencies.resolve(ctx, o.deps.Currencies, tc.CurrencyCode)
			if err != nil {
				return evidenceUnavailable, fmt.Sprintf("resolve currency %s of token %s: %v", tc.CurrencyCode, wantToken, err)
			}
			if tokenCurrencyUID != b.CurrencyUID {
				return evidenceContradicted, fmt.Sprintf("the log at %s#%d is token %s, configured as currency %s (%s), but the booking credits currency %s",
					txHash, txLogSeq, wantToken, tc.CurrencyCode, tokenCurrencyUID, b.CurrencyUID)
			}
		}
		if !s.Amount.Equal(b.Amount) {
			return evidenceContradicted, fmt.Sprintf("the log at %s#%d moved %s, the booking claims %s", txHash, txLogSeq, s.Amount.String(), b.Amount.String())
		}
		addr, err := core.ChecksumAddress(s.To)
		if err != nil {
			return evidenceUnavailable, fmt.Sprintf("normalize recipient %q: %v", s.To, err)
		}
		da, err := o.deps.Registry.GetByAddress(ctx, addr)
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return evidenceContradicted, fmt.Sprintf("the log at %s#%d paid %s, which is not a registered deposit address", txHash, txLogSeq, addr)
			}
			return evidenceUnavailable, fmt.Sprintf("resolve recipient %s: %v", addr, err)
		}
		if da.AccountHolder != b.AccountHolder {
			return evidenceContradicted, fmt.Sprintf("the log at %s#%d paid holder %d's address, the booking credits holder %d", txHash, txLogSeq, da.AccountHolder, b.AccountHolder)
		}
		return evidenceCorroborated, ""
	}
	return evidenceContradicted, fmt.Sprintf("block %d carries no transfer %s#%d to any registered address", blockNumber, txHash, txLogSeq)
}

// recordEvidenceMiss / clearEvidenceMiss count consecutive contradictions per
// booking -- see WithConfirmationEvidenceMisses. In memory, same rationale as
// the other two counters: a restart can only delay the escalation to review,
// and nothing is credited while the count is below the threshold either way.
func (o *Onchain) recordEvidenceMiss(bookingUID string) int32 {
	o.evidenceMissMu.Lock()
	defer o.evidenceMissMu.Unlock()
	o.evidenceMiss[bookingUID]++
	return o.evidenceMiss[bookingUID]
}

func (o *Onchain) clearEvidenceMiss(bookingUID string) {
	o.evidenceMissMu.Lock()
	defer o.evidenceMissMu.Unlock()
	delete(o.evidenceMiss, bookingUID)
}

// recordDeepMiss / clearDeepMiss are recordShallowMiss / clearShallowMiss
// for the CONFIRMED side of the lifecycle -- see WithDeepReorgMisses. Kept
// as their own pair rather than sharing the shallow map: a booking's
// pre-threshold miss streak must not count toward the decision to reverse
// its already-posted journal.
func (o *Onchain) recordDeepMiss(bookingUID string) int32 {
	o.deepMissMu.Lock()
	defer o.deepMissMu.Unlock()
	o.deepMiss[bookingUID]++
	return o.deepMiss[bookingUID]
}

func (o *Onchain) clearDeepMiss(bookingUID string) {
	o.deepMissMu.Lock()
	defer o.deepMissMu.Unlock()
	delete(o.deepMiss, bookingUID)
}

// recordReorgAnomaly persists (or refreshes) a chain anomaly, logging a
// failure to do so rather than swallowing it. The row is the ONLY trace that
// outlives the recheck window and the process, so a write failure here is
// the difference between an on-call engineer having a queue to work and
// having nothing at all -- see ReorgRecorder.
func (o *Onchain) recordReorgAnomaly(ctx context.Context, kind, bookingUID string, chainID int64, txHash, journalUID string) {
	if o.deps.ReorgRecorder == nil {
		// Run refuses to start in this state whenever a ChainReader is
		// configured; reaching here means a direct NewOnchain caller drove a
		// recheck without one. Say so loudly instead of dropping the fact.
		o.log().Error("service: onchain: chain anomaly detected but no ReorgRecorder is wired -- this detection leaves no durable trace (wire service.WithReorgRecorder)",
			"kind", kind, "booking_uid", bookingUID, "chain_id", chainID, "tx_hash", txHash)
		return
	}
	if err := o.deps.ReorgRecorder.RecordReorg(ctx, kind, bookingUID, chainID, txHash, journalUID); err != nil {
		o.log().Error("service: onchain: record chain anomaly failed",
			"kind", kind, "booking_uid", bookingUID, "chain_id", chainID, "tx_hash", txHash, "error", err)
	}
}

// recordReorgObservation records whether an anomaly's transaction is
// on chain, as just observed. Only a flip is persisted (ReorgRecorder); the
// call is made on every observation so the flip is never missed. A write
// failure is logged, not returned, for the same reason as
// recordReorgAnomaly: the recheck must go on to the next anomaly.
func (o *Onchain) recordReorgObservation(ctx context.Context, kind, bookingUID string, chainID int64, txHash string, txIncluded bool) {
	if o.deps.ReorgRecorder == nil {
		return // recordReorgAnomaly already says so loudly
	}
	if err := o.deps.ReorgRecorder.RecordReorgObservation(ctx, kind, bookingUID, txIncluded); err != nil {
		o.log().Error("service: onchain: record chain anomaly observation failed",
			"kind", kind, "booking_uid", bookingUID, "chain_id", chainID, "tx_hash", txHash, "tx_included", txIncluded, "error", err)
	}
}

// --- confirmed deposit deep-reorg recheck ---

func (o *Onchain) recheckConfirmedDeposits(ctx context.Context) error {
	var errs []error
	// Open anomalies are revisited FIRST, and unconditionally: the recheck
	// window below is a cost bound on FINDING new anomalies, never a licence
	// to stop reporting one already found (G-M8).
	if err := o.recheckOpenAnomalies(ctx); err != nil {
		errs = append(errs, err)
	}
	depositUID, err := o.classes.resolve(ctx, o.deps.Classifications, presets.DepositClassificationCode)
	if err != nil {
		o.log().Error("service: onchain: reorg recheck: resolve deposit classification failed", "error", err)
		return errors.Join(append(errs, fmt.Errorf("reorg recheck: resolve deposit classification: %w", err))...)
	}
	cache := newBlockCache()
	cursor := ""
	for {
		bookings, next, err := o.deps.BookingReader.ListBookings(ctx, core.BookingFilter{
			ClassificationUID: depositUID,
			Status:            "confirmed",
			Cursor:            cursor,
			Limit:             200,
		})
		if err != nil {
			o.log().Error("service: onchain: reorg recheck: list bookings failed", "error", err)
			errs = append(errs, fmt.Errorf("reorg recheck: list confirmed bookings: %w", err))
			return errors.Join(errs...)
		}
		for i := range bookings {
			if err := o.recheckOneConfirmedDeposit(ctx, cache, &bookings[i]); err != nil {
				errs = append(errs, err)
			}
		}
		if next == "" {
			return errors.Join(errs...)
		}
		cursor = next
	}
}

// recheckOpenAnomalies re-observes every unresolved anomaly row, no matter
// how old the booking is, and reports what it finds:
//
//   - a deep reorg still absent from the chain: the alert repeats, and
//     last_seen_at advances, so "still true" is distinguishable from "nobody
//     has looked since" (working-agreements §3).
//   - a deep reorg back on the chain: reported as such. It is NOT auto-
//     resolved -- an operator may already have posted a reversal, and this
//     library must not decide that a reversed credit is now valid again.
//   - a deposit this watcher failed whose transaction is on the chain after
//     all: the loudest case in the file. The holder is owed money the
//     lifecycle cannot re-credit (failed is terminal, and the booking's
//     idempotency key absorbs every future sighting), so the only possible
//     remedy is a human, and the only reason they can act at all is that
//     the row exists (G-M1 / G-M8).
func (o *Onchain) recheckOpenAnomalies(ctx context.Context) error {
	if o.deps.ReorgRecorder == nil {
		return nil
	}
	anomalies, err := o.deps.ReorgRecorder.ListOpenReorgs(ctx, 200)
	if err != nil {
		o.log().Error("service: onchain: reorg recheck: list open anomalies failed", "error", err)
		return fmt.Errorf("reorg recheck: list open anomalies: %w", err)
	}
	var errs []error
	for _, a := range anomalies {
		included, err := o.deps.Reader.TxIncluded(ctx, a.ChainID, a.TxHash)
		if err != nil {
			o.log().Error("service: onchain: reorg recheck: tx included check failed",
				"kind", a.Kind, "booking_uid", a.BookingUID, "chain_id", a.ChainID, "tx_hash", a.TxHash, "error", err)
			errs = append(errs, fmt.Errorf("reorg recheck: anomaly %s: tx included on chain %d: %w", a.UID, a.ChainID, err))
			continue
		}
		// Every successful observation is offered to the store; only a flip
		// of the conclusion is written, and that flip is what refuses an
		// operator close-out decided on the opposite view (F5). Repeated
		// identical observations below still bump last_seen_at, which no
		// close-out is compared against (review-deposit R-1).
		o.recordReorgObservation(ctx, a.Kind, a.BookingUID, a.ChainID, a.TxHash, included)
		switch {
		case a.Kind == core.ReorgKindDeepReorg && !included:
			o.log().Warn("service: onchain: deposit.reorg_unresolved: confirmed deposit's tx is still off chain",
				"booking_uid", a.BookingUID, "chain_id", a.ChainID, "tx_hash", a.TxHash,
				"journal_uid", a.JournalUID, "detected_at", a.DetectedAt.UTC().Format(time.RFC3339))
			o.metrics().DepositReorgDetected(a.ChainID)
			o.recordReorgAnomaly(ctx, a.Kind, a.BookingUID, a.ChainID, a.TxHash, a.JournalUID)
		case a.Kind == core.ReorgKindDeepReorg && included:
			o.log().Warn("service: onchain: deposit.reorg_tx_returned: confirmed deposit's tx is back on chain -- resolve this anomaly if no reversal was posted",
				"booking_uid", a.BookingUID, "chain_id", a.ChainID, "tx_hash", a.TxHash, "journal_uid", a.JournalUID)
		case a.Kind == core.ReorgKindShallowReorgFailed && included:
			o.log().Error("service: onchain: deposit.failed_tx_returned: this deposit was failed as a shallow reorg but its tx IS on chain -- it can only be credited by a human",
				"booking_uid", a.BookingUID, "chain_id", a.ChainID, "tx_hash", a.TxHash)
			o.metrics().DepositReviewRequired(a.ChainID, reviewReasonShallowReorgReturned)
			o.recordReorgAnomaly(ctx, a.Kind, a.BookingUID, a.ChainID, a.TxHash, a.JournalUID)
		}
	}
	return errors.Join(errs...)
}

// recheckOneConfirmedDeposit re-observes one confirmed deposit. Same
// error/skip split as recheckOneDeposit: a booking that can never be checked
// (unparseable metadata) is a Warn, an observation that failed is an error.
func (o *Onchain) recheckOneConfirmedDeposit(ctx context.Context, cache *blockCache, b *core.Booking) error {
	chainID, txHash, _, blockNumber, ok := parseDepositMeta(b.Metadata)
	if !ok {
		// Same silent-skip shape as recheckOneDeposit's (which at least
		// logged): a confirmed deposit whose identity metadata cannot be
		// parsed is excluded from reorg detection entirely, so it must not
		// be excluded quietly as well.
		o.log().Warn("service: onchain: reorg recheck: confirmed deposit booking missing identity metadata, it cannot be checked for reorgs", "booking_uid", b.UID)
		return nil
	}
	latest, err := o.latestBlock(ctx, cache, chainID)
	if err != nil {
		o.log().Error("service: onchain: reorg recheck: latest block failed", "chain_id", chainID, "error", err)
		return fmt.Errorf("reorg recheck booking %s: latest block on chain %d: %w", b.UID, chainID, err)
	}
	if latest-blockNumber > o.reorgRecheckWindow {
		return nil // old enough to be treated as final; bounds recheck cost
	}
	included, err := o.deps.Reader.TxIncluded(ctx, chainID, txHash)
	if err != nil {
		o.log().Error("service: onchain: reorg recheck: tx included check failed", "chain_id", chainID, "tx_hash", txHash, "error", err)
		return fmt.Errorf("reorg recheck booking %s: tx included on chain %d: %w", b.UID, chainID, err)
	}
	if included {
		// On chain: the miss streak (if any) was noise, same as the shallow
		// path's clearShallowMiss.
		o.clearDeepMiss(b.UID)
		// Offered to the store all the same (review-deposit R-3 follow-up,
		// I-63): if this booking has a deep reorg closed out while its tx was
		// off chain -- reversed, accepted as a loss -- the tx being back
		// contradicts that close-out and reopens the anomaly (a reversed
		// credit on a real deposit means the holder is owed). With no
		// anomaly history this records nothing; with an open one it is the
		// same flip recheckOpenAnomalies records.
		o.recordReorgObservation(ctx, core.ReorgKindDeepReorg, b.UID, chainID, txHash, true)
		return nil
	}
	o.handleReorg(ctx, b, chainID, o.recordDeepMiss(b.UID))
	return nil
}

// handleReorg reports a deep reorg -- always -- and reverses the deposit's
// journal only under ReorgPolicyAutoReverse AND only once misses (the count
// of CONSECUTIVE observations that the transaction is not on chain) has
// reached deepReorgMisses. See WithDeepReorgMisses for why the irreversible
// half needs corroboration and the reporting half does not (M-1).
func (o *Onchain) handleReorg(ctx context.Context, b *core.Booking, chainID int64, misses int32) {
	o.log().Warn("service: onchain: deep reorg detected", "booking_uid", b.UID, "channel_ref", b.ChannelRef, "chain_id", chainID, "policy", o.reorgPolicy,
		"consecutive_misses", misses, "auto_reverse_threshold", o.deepReorgMisses)
	o.metrics().DepositReorgDetected(chainID)

	// Persist before deciding what to do about it, and under BOTH policies
	// (G-M8): under manual the row IS the handling -- it is what tells an
	// on-call engineer which booking to verify against a second source, and
	// it survives the recheck window that used to silence the alert after
	// ~17 minutes on a fast chain. Under auto_reverse it records that an
	// automatic debit happened, which is not something to leave to a log
	// line either.
	_, txHash, _, _, _ := parseDepositMeta(b.Metadata)
	o.recordReorgAnomaly(ctx, core.ReorgKindDeepReorg, b.UID, chainID, txHash, b.JournalUID)
	// An open row may have last recorded the tx back on chain; this
	// in-window detection is the opposite conclusion and must flip it (a new
	// row already opens with tx_included = false, so this is then a no-op).
	// With the anomaly closed out, RecordReorg above wrote nothing, and this
	// is what decides: a close-out decided on "back on chain" is
	// contradicted and reopens; one decided on "off chain" is not (I-63).
	o.recordReorgObservation(ctx, core.ReorgKindDeepReorg, b.UID, chainID, txHash, false)

	if o.reorgPolicy != core.ReorgPolicyAutoReverse {
		// Manual (default): alert plus the durable row above; on-call
		// reverses via RUNBOOK §12 and closes the anomaly out.
		return
	}
	if misses < o.deepReorgMisses {
		// One observation is not evidence (WithDeepReorgMisses). The anomaly
		// row above is already open and the counter already fired, so this
		// is a delay in the automatic DEBIT only -- nothing about the
		// detection is withheld, and an operator watching
		// ledger_deposit_reorg_detected_total sees it on the first tick.
		o.log().Warn("service: onchain: auto-reverse withheld: waiting for corroboration before debiting",
			"booking_uid", b.UID, "chain_id", chainID, "journal_uid", b.JournalUID,
			"consecutive_misses", misses, "threshold", o.deepReorgMisses)
		return
	}
	if b.JournalUID == "" {
		o.log().Error("service: onchain: auto-reverse: confirmed booking has no journal_uid, cannot reverse", "booking_uid", b.UID)
		return
	}
	reason := fmt.Sprintf("chain reorg auto-reverse: booking %s tx %s no longer included on chain %d", b.UID, b.ChannelRef, chainID)
	if _, err := o.deps.Journals.ReverseJournal(ctx, b.JournalUID, reason); err != nil {
		if errors.Is(err, core.ErrConflict) {
			// Already reversed by a prior tick -- ReverseJournal's own
			// idempotency guard is the dedupe mechanism here, since a
			// terminal ("confirmed") booking's status/metadata cannot be
			// updated to mark "already handled" (Lifecycle forbids any
			// transition out of a terminal state, even to itself).
			return
		}
		o.log().Error("service: onchain: auto-reverse: reverse journal failed", "booking_uid", b.UID, "journal_uid", b.JournalUID, "error", err)
		return
	}
	o.clearDeepMiss(b.UID)
	o.log().Warn("service: onchain: auto-reverse: reversal journal posted", "booking_uid", b.UID, "journal_uid", b.JournalUID,
		"consecutive_misses", misses)
}

// --- sweep ---

// RunSweepOnce runs a single sweep evaluation for policy outside of Run's
// ticker loop -- useful for an ops-triggered manual sweep and for tests. Does
// not take the advisory lock Run's per-policy loop wraps this in; callers
// invoking it alongside a running Run should be aware of that (design doc §4
// single-flight is a Run-loop property, not enforced here).
func (o *Onchain) RunSweepOnce(ctx context.Context, policy core.SweepPolicy) error {
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("service: onchain: run sweep once: %w", err)
	}
	return o.sweepTick(ctx, policy)
}

func (o *Onchain) sweepTick(ctx context.Context, policy core.SweepPolicy) error {
	if o.deps.Scanner == nil || o.deps.Sweeper == nil {
		return fmt.Errorf("sweep: scanner/sweeper not configured: %w", core.ErrInvalidInput)
	}
	cfg, ok := o.chains[policy.ChainID]
	if !ok {
		return fmt.Errorf("sweep: chain %d not configured: %w", policy.ChainID, core.ErrInvalidInput)
	}

	gasPrice, err := o.deps.Sweeper.GasPrice(ctx, policy.ChainID)
	if err != nil {
		return fmt.Errorf("sweep: gas price: %w", err)
	}
	if gasPrice.GreaterThan(policy.GasCeiling) {
		o.log().Info("service: onchain: sweep: gas price above ceiling, skipping round", "chain_id", policy.ChainID, "token", policy.Token, "gas_price", gasPrice.String(), "ceiling", policy.GasCeiling.String())
		return nil
	}

	inFlight, err := o.findInFlightSweep(ctx, policy.ChainID, policy.Token)
	if err != nil {
		return err
	}
	if inFlight != nil {
		return o.advanceSweep(ctx, inFlight, policy, sweepResumed)
	}

	// M5 hardening: a booking that exhausted its gas-bump retries and
	// transitioned to terminal "failed" (advanceSweep/recheckSweepSent
	// below) is invisible to findInFlightSweep (it only looks at
	// pending/sent) -- without this lookup, the code below would try to
	// CreateBooking a fresh sweep whose idempotency key collides with the
	// failed booking's whenever NextNonce still reports the same nonce
	// (the common case: the failed tx's nonce slot is never actually freed
	// by anything we do), silently returning that same terminal "failed"
	// booking forever and permanently stalling this (chain,token)'s
	// collection. See reviveFailedSweep.
	failed, err := o.findFailedSweep(ctx, policy.ChainID, policy.Token)
	if err != nil {
		return err
	}

	addrRows, err := o.deps.Registry.ListAddresses(ctx)
	if err != nil {
		return fmt.Errorf("sweep: list addresses: %w", err)
	}
	addrs := make([]string, len(addrRows))
	for i, a := range addrRows {
		addrs[i] = a.Address
	}
	if len(addrs) == 0 {
		return nil
	}

	balances, unreadable, err := o.deps.Scanner.ScanBalances(ctx, policy.ChainID, policy.Token, addrs)
	if err != nil {
		return fmt.Errorf("sweep: scan balances: %w", err)
	}
	if len(unreadable) > 0 {
		// m-10 (2026-08-26 independent review, third pass): unreadable
		// addresses are excluded from balances (never defaulted to zero --
		// core.ChainScanner's fail-closed contract), but the round proceeds
		// with whatever WAS readable rather than aborting entirely over
		// them; they simply retry on the next tick. That "proceed anyway"
		// must not be silent (working-agreements §3), hence both the Warn
		// and the counter.
		o.log().Warn("service: onchain: sweep: some addresses unreadable this round, retrying next cycle",
			"chain_id", policy.ChainID, "token", policy.Token,
			"unreadable_count", len(unreadable), "addresses", unreadable)
		o.metrics().SweepAddressUnreadable(policy.ChainID, len(unreadable))
	}

	eligible := make([]string, 0, len(balances))
	for addr, bal := range balances {
		if bal.GreaterThanOrEqual(policy.MinThreshold) {
			eligible = append(eligible, addr)
		}
	}
	if len(eligible) == 0 {
		return nil
	}
	sort.Strings(eligible) // deterministic batch composition
	if int32(len(eligible)) > policy.BatchLimit {
		eligible = eligible[:policy.BatchLimit]
	}
	total := decimal.Zero
	for _, addr := range eligible {
		total = total.Add(balances[addr])
	}

	nonce, err := o.deps.Sweeper.NextNonce(ctx, policy.ChainID)
	if err != nil {
		return fmt.Errorf("sweep: next nonce: %w", err)
	}

	currencyUID, unattributed, err := o.resolveSweepCurrency(ctx, cfg, policy.Token)
	if err != nil {
		return err
	}

	if unattributed {
		o.log().Warn("service: onchain: sweep.unattributed: collecting token with no ledger attribution", "chain_id", policy.ChainID, "token", policy.Token, "amount", total.String(), "address_count", len(eligible))
		o.metrics().SweepUnattributed(policy.ChainID)
	}

	if failed != nil {
		return o.reviveFailedSweep(ctx, failed, nonce, eligible, policy)
	}

	idemKey := fmt.Sprintf(core.IdempotencyPrefixSweep+"%d-%s-%d", policy.ChainID, policy.Token, nonce)
	booking, err := o.deps.Booker.CreateBooking(ctx, core.CreateBookingInput{
		ClassificationCode: presets.SweepClassificationCode,
		AccountHolder:      sweepSystemHolder(policy.ChainID),
		CurrencyUID:        currencyUID,
		Amount:             total,
		IdempotencyKey:     idemKey,
		ChannelName:        onchainChannelName,
		Metadata: map[string]string{
			"chain_id":  strconv.FormatInt(policy.ChainID, 10),
			"token":     policy.Token,
			"nonce":     strconv.FormatUint(nonce, 10),
			"addresses": strings.Join(eligible, ","),
		},
	})
	if err != nil {
		return fmt.Errorf("sweep: create booking: %w", err)
	}

	return o.advanceSweep(ctx, booking, policy, sweepJustCreated)
}

// sweepReviveKey, sweepSentKey, sweepConfirmedKey and sweepFailedKey derive
// Booker.Transition's mandatory idempotency key (I-3) for each step of a
// sweep booking's saga. Unlike the deposit lifecycle, SweepLifecycle has a
// real cycle -- failed -> pending -> sent -> confirmed|failed
// (presets/sweep.go: gas-bump exhaustion revives the SAME booking rather
// than minting a new one, reviveFailedSweep's doc comment) -- so the SAME
// booking legitimately revisits "pending", "sent" and "failed" once per
// revival. A key of just (booking, to_status) collides across two
// genuinely different revivals; each helper below folds in the on-chain
// broadcast tx hash that uniquely identifies which cycle a given call
// belongs to.
//
//   - sweepSentKey/sweepConfirmedKey key off the tx hash of THIS call's own
//     broadcast (BatchSweep mints a fresh hash on every call, initial send or
//     gas-bump), so distinct broadcasts always get distinct keys.
//   - sweepFailedKey keys off the booking's persisted ChannelRef, which
//     recheckSweepSent's sent->failed transition deliberately leaves
//     unchanged across in-cycle gas-bumps (see that function's doc comment)
//     but which IS refreshed to a new broadcast hash every time the booking
//     re-enters "sent" via a revival -- so it is stable within one cycle and
//     distinct across cycles, exactly matching how many times "failed" can
//     legitimately be reached.
//   - sweepReviveKey keys off the failed booking's own ChannelRef for the
//     same reason: it identifies which failed cycle is being revived, so two
//     distinct revivals (of two distinct failed cycles) never collide.
func sweepSentKey(bookingUID, txHash string) string {
	return fmt.Sprintf(core.IdempotencyPrefixSweep+"sent-%s-%s", bookingUID, txHash)
}

func sweepConfirmedKey(bookingUID, txHash string) string {
	return fmt.Sprintf(core.IdempotencyPrefixSweep+"confirmed-%s-%s", bookingUID, txHash)
}

func sweepFailedKey(bookingUID, cycleChannelRef string) string {
	return fmt.Sprintf(core.IdempotencyPrefixSweep+"failed-%s-%s", bookingUID, cycleChannelRef)
}

func sweepReviveKey(failedBookingUID, failedCycleChannelRef string) string {
	return fmt.Sprintf(core.IdempotencyPrefixSweep+"revive-%s-%s", failedBookingUID, failedCycleChannelRef)
}

// reviveFailedSweep re-drives a sweep booking that exhausted its gas-bump
// retries and was transitioned to terminal "failed" (SweepLifecycle's
// failed->pending retry edge, presets/sweep.go), instead of leaving it
// stuck forever (M5).
//
// Nonce lifecycle: failed's signerNonce was broadcast repeatedly (up to
// maxSweepBumps times, each a fee-bump replacement of the SAME nonce) but
// never observed included on-chain. From the signer EOA's perspective that
// nonce slot is still "next" -- NextNonce (PendingNonceAt) will keep
// reporting it until either the stuck tx eventually lands, or something
// external moves the EOA past it (an on-call operator manually clearing it
// per RUNBOOK, or the node's mempool view of it changing). The nonce
// passed in here is a FRESH NextNonce call made by the caller (sweepTick):
// if the EOA has moved on, it is a genuinely new nonce; if not, it is the
// same stale value and this retry re-attempts with current gas pricing.
//
// The failed booking is reused via Transition rather than a new
// CreateBooking call: its idempotency key was minted against its now-stale
// nonce and can never be safely reissued (a second CreateBooking with a
// colliding key is exactly the ErrConflict/silent-no-op M5 describes), so
// there is deliberately no "new booking key" here to collide with anything
// -- reusing the same booking UID both avoids that collision and keeps one
// audit trail per (chain,token) sweep saga. Metadata (nonce, addresses) is
// refreshed to the just-rescanned values; the booking's original Amount
// column is immutable and is not corrected to the re-scanned total (sweep
// bookings never drive accounting -- design doc §4 -- so this is cosmetic).
func (o *Onchain) reviveFailedSweep(ctx context.Context, failed *core.Booking, nonce uint64, eligible []string, policy core.SweepPolicy) error {
	if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
		BookingUID: failed.UID,
		ToStatus:   "pending",
		Source:     onchainSource,
		Metadata: map[string]string{
			"nonce":     strconv.FormatUint(nonce, 10),
			"addresses": strings.Join(eligible, ","),
		},
		IdempotencyKey: sweepReviveKey(failed.UID, failed.ChannelRef),
	}); err != nil {
		return fmt.Errorf("sweep: revive failed booking %s: %w", failed.UID, err)
	}
	revived, err := o.deps.BookingReader.GetBooking(ctx, failed.UID)
	if err != nil {
		return fmt.Errorf("sweep: revive failed booking %s: reload: %w", failed.UID, err)
	}
	return o.advanceSweep(ctx, revived, policy, sweepJustCreated)
}

// resolveSweepCurrency looks up the ledger currency a sweep batch's booking
// is denominated in (every booking needs one, even though sweep never posts
// a journal) and reports whether the token is outside the deposit-side
// CreditTokens allowlist (design doc §4: native/non-whitelisted collection
// has no corresponding user ledger balance).
func (o *Onchain) resolveSweepCurrency(ctx context.Context, cfg core.ChainConfig, token string) (currencyUID string, unattributed bool, err error) {
	tc, ok := cfg.SweepTokens[token]
	if !ok {
		return "", false, fmt.Errorf("sweep: token %q not in chain %d sweep_tokens allowlist: %w", token, cfg.ChainID, core.ErrInvalidInput)
	}
	currencyUID, err = o.currencies.resolve(ctx, o.deps.Currencies, tc.CurrencyCode)
	if err != nil {
		return "", false, fmt.Errorf("sweep: %w", err)
	}
	_, credited := cfg.CreditTokens[token]
	return currencyUID, !credited, nil
}

// findInFlightSweep returns the (chain,token)'s currently in-flight sweep
// booking, if any -- one still being actively driven toward a terminal
// state (as opposed to "failed", which is terminal-but-stuck; see
// findFailedSweep/reviveFailedSweep).
func (o *Onchain) findInFlightSweep(ctx context.Context, chainID int64, token string) (*core.Booking, error) {
	return o.findSweepBookingByStatus(ctx, chainID, token, "pending", "sent")
}

// findFailedSweep returns the (chain,token)'s sweep booking currently
// parked in terminal "failed" (gas-bump retries exhausted without
// on-chain inclusion), if any -- see reviveFailedSweep (M5).
func (o *Onchain) findFailedSweep(ctx context.Context, chainID int64, token string) (*core.Booking, error) {
	return o.findSweepBookingByStatus(ctx, chainID, token, "failed")
}

func (o *Onchain) findSweepBookingByStatus(ctx context.Context, chainID int64, token string, statuses ...core.Status) (*core.Booking, error) {
	sweepUID, err := o.classes.resolve(ctx, o.deps.Classifications, presets.SweepClassificationCode)
	if err != nil {
		return nil, fmt.Errorf("sweep: resolve sweep classification: %w", err)
	}
	chainIDStr := strconv.FormatInt(chainID, 10)
	for _, status := range statuses {
		cursor := ""
		for {
			bookings, next, err := o.deps.BookingReader.ListBookings(ctx, core.BookingFilter{
				ClassificationUID: sweepUID,
				Status:            string(status),
				Cursor:            cursor,
				Limit:             100,
			})
			if err != nil {
				return nil, fmt.Errorf("sweep: list bookings (status=%s): %w", status, err)
			}
			for i := range bookings {
				b := bookings[i]
				if b.Metadata["chain_id"] == chainIDStr && b.Metadata["token"] == token {
					return &b, nil
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
	}
	return nil, nil
}

// sweepTargets resolves each address to a core.SweepTarget (address +
// account holder) via the registry. The factory's on-chain batchSweep ABI
// takes CREATE2 salts (account holder ids), not addresses -- CREATE2
// derivation is one-way, so chains/evm cannot recover a holder's salt from
// its address alone; this is the point where that gap gets closed, using
// data the registry already has.
func (o *Onchain) sweepTargets(ctx context.Context, addrs []string) ([]core.SweepTarget, error) {
	targets := make([]core.SweepTarget, 0, len(addrs))
	for _, addr := range addrs {
		da, err := o.deps.Registry.GetByAddress(ctx, addr)
		if err != nil {
			return nil, fmt.Errorf("resolve sweep target %s: %w", addr, err)
		}
		targets = append(targets, core.SweepTarget{Address: da.Address, AccountHolder: da.AccountHolder})
	}
	return targets, nil
}

// sweepOrigin tells advanceSweep how the booking it is about to dispatch
// reached it, which decides whether a broadcast at the booking's nonce could
// already have happened (G-M5).
type sweepOrigin int

const (
	// sweepJustCreated: this tick created the booking (or revived it) with a
	// nonce it obtained from NextNonce moments ago, so no broadcast for it
	// can be outstanding.
	sweepJustCreated sweepOrigin = iota
	// sweepResumed: this booking was found already sitting in pending by
	// findInFlightSweep, i.e. some earlier tick may have broadcast at its
	// nonce and failed before recording the tx hash.
	sweepResumed
)

func (o *Onchain) advanceSweep(ctx context.Context, b *core.Booking, policy core.SweepPolicy, origin sweepOrigin) error {
	chainID, err := strconv.ParseInt(b.Metadata["chain_id"], 10, 64)
	if err != nil {
		return fmt.Errorf("sweep: booking %s missing chain_id metadata: %w", b.UID, core.ErrInvalidInput)
	}
	token := b.Metadata["token"]
	nonce, err := strconv.ParseUint(b.Metadata["nonce"], 10, 64)
	if err != nil {
		return fmt.Errorf("sweep: booking %s missing nonce metadata: %w", b.UID, core.ErrInvalidInput)
	}
	addrs := strings.Split(b.Metadata["addresses"], ",")

	switch b.Status {
	case "confirmed", "failed":
		return nil
	case "pending":
		if origin == sweepResumed {
			// This booking was already pending when the tick started, so an
			// earlier tick may have broadcast at its nonce and then failed
			// to persist the hash (BatchSweep succeeds -> the tx is in the
			// mempool -> Transition(sent) fails -> the hash is gone and
			// ChannelRef is empty). Re-broadcasting blindly is what used to
			// happen, and it is the worst of the options: if the earlier tx
			// landed, every future tick gets "nonce too low" and this
			// chain's collection stops forever; if it is still pending, the
			// replacement goes out underpriced with no fee floor to beat.
			//
			// The chain settles it. The signer EOA is single-deployment by
			// design (design doc §4 "一把 sweeper key 只允许一个部署使用"),
			// so a pending nonce ABOVE this booking's can only mean our own
			// broadcast consumed it. Fail closed and let an operator
			// reconcile per RUNBOOK §15 (G-M5).
			pendingNonce, err := o.deps.Sweeper.NextNonce(ctx, chainID)
			if err != nil {
				return fmt.Errorf("sweep: verify nonce before rebroadcast: %w", err)
			}
			if pendingNonce > nonce {
				// The one condition in this file that blocks a (chain,
				// token)'s collection INDEFINITELY -- every later tick finds
				// this same booking in pending and returns the same
				// ErrConflict -- and it had no counter of its own, only a
				// log line and an indirect job_tick_failed (M-3). RUNBOOK
				// §15's orphaned-broadcast subsection is the recovery.
				o.metrics().SweepOrphanedBroadcast(chainID)
				o.log().Error("service: onchain: sweep.orphaned_broadcast: booking is pending but its nonce is already spent on chain -- a broadcast was lost before its tx hash could be persisted; refusing to rebroadcast",
					"booking_uid", b.UID, "chain_id", chainID, "token", token,
					"booking_nonce", nonce, "pending_nonce", pendingNonce)
				return fmt.Errorf("sweep: booking %s is pending at nonce %d but the signer's pending nonce is already %d -- the earlier broadcast's tx hash was lost; recover it manually per RUNBOOK §15 before this (chain,token) can sweep again: %w",
					b.UID, nonce, pendingNonce, core.ErrConflict)
			}
		}
		targets, err := o.sweepTargets(ctx, addrs)
		if err != nil {
			return fmt.Errorf("sweep: resolve targets: %w", err)
		}
		// Same ceiling check as the gas-bump path, against the same
		// quantity: what THIS broadcast will bid (G-M4's sibling, found by
		// scanning for the shape rather than the instance).
		//
		// sweepTick's own gate ran before this booking's nonce was even
		// known, and it compared the market price -- which is only what a
		// truly first-ever dispatch pays. This branch is also how a REVIVED
		// booking is dispatched (reviveFailedSweep -> advanceSweep), and a
		// revival keeps the failed booking's nonce, whose slot the chain
		// never freed. The adapter then finds its own record of what it last
		// paid at that nonce and bids >=12.5% over it, i.e. over whatever
		// the exhausted bump ladder had already climbed to -- while the only
		// gate that ran had looked at the market price. Asking for the
		// (nonce, "") quote closes that: with no prior fee for the nonce it
		// returns the market price, so a genuine first dispatch is
		// unaffected.
		dispatchPrice, err := o.deps.Sweeper.ReplacementGasPrice(ctx, chainID, nonce, "")
		if err != nil {
			return fmt.Errorf("sweep: dispatch gas price: %w", err)
		}
		if dispatchPrice.GreaterThan(policy.GasCeiling) {
			o.log().Info("service: onchain: sweep dispatch skipped: the bid for this nonce exceeds GasCeiling",
				"booking_uid", b.UID, "chain_id", chainID, "token", token, "nonce", nonce,
				"dispatch_gwei", dispatchPrice.String(), "gas_ceiling_gwei", policy.GasCeiling.String())
			return nil
		}
		// First-ever dispatch for this (chain, token, nonce): nothing to
		// replace yet, so priorTxHash is empty.
		txHash, err := o.deps.Sweeper.BatchSweep(ctx, chainID, token, targets, nonce, "")
		if err != nil {
			return fmt.Errorf("sweep: batch sweep: %w", err)
		}
		// Start this booking's stuck timer at the broadcast, on this
		// process's clock (see sweepClock).
		o.markSweepBroadcast(b.UID)
		if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
			BookingUID:     b.UID,
			ToStatus:       "sent",
			ChannelRef:     txHash,
			Source:         onchainSource,
			IdempotencyKey: sweepSentKey(b.UID, txHash),
		}); err != nil {
			return fmt.Errorf("sweep: transition sent: %w", err)
		}
		o.trackSweepTx(b.UID, txHash)
		return nil
	case "sent":
		return o.recheckSweepSent(ctx, b, chainID, token, nonce, addrs, policy)
	default:
		return nil
	}
}

// recheckSweepSent polls a broadcast sweep transaction for inclusion, and
// gas-bumps (re-broadcasts with the same nonce) if it has been stuck longer
// than sweepStuckAfter. The latest broadcast tx hash for a gas-bumped
// booking is tracked in-memory only (see sweepTx doc comment) -- the
// booking's persisted ChannelRef reflects only the *first* broadcast
// attempt, since Transition's same-status idempotency guard rejects a
// changed ChannelRef on repeat "sent" calls (by design: it protects against
// silently reassigning a booking's channel reference). This is safe under
// design doc §4's single-deployment constraint for the sweeper key; after a
// process restart the in-memory map is empty and this loop falls back to
// checking the original ChannelRef, at worst issuing one extra harmless
// gas-bump re-broadcast for the same nonce.
func (o *Onchain) recheckSweepSent(ctx context.Context, b *core.Booking, chainID int64, token string, nonce uint64, addrs []string, policy core.SweepPolicy) error {
	txHash := o.currentSweepTx(b.UID)
	if txHash == "" {
		txHash = b.ChannelRef
	}
	included, err := o.deps.Reader.TxIncluded(ctx, chainID, txHash)
	if err != nil {
		return fmt.Errorf("sweep: tx included: %w", err)
	}
	if included {
		if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
			BookingUID:     b.UID,
			ToStatus:       "confirmed",
			ChannelRef:     txHash,
			Source:         onchainSource,
			IdempotencyKey: sweepConfirmedKey(b.UID, txHash),
		}); err != nil {
			return fmt.Errorf("sweep: transition confirmed: %w", err)
		}
		o.forgetSweepTx(b.UID)
		return nil
	}

	// Stuck timer: measured from this process's own record of when the wait
	// began (broadcast, first observation, or the last gas-bump), NOT from
	// bookings.updated_at -- see the sweepClock field for the two bugs that
	// made the old comparison wrong in both directions (G-M4, G-m6).
	waitingSince, ok := o.sweepWaitStart(b.UID)
	if !ok {
		// First time this process has seen this booking in "sent" (a
		// restart, or another replica broadcast it). Start the clock now
		// rather than assume a wait we did not observe: the only cost is
		// deferring the first bump by up to sweepStuckAfter, which is the
		// safe direction (RUNBOOK §15's residual limitation).
		o.markSweepBroadcast(b.UID)
		return nil
	}
	if time.Since(waitingSince) < o.sweepStuckAfter {
		return nil
	}
	bumps := o.sweepBumpCount(b.UID)
	if bumps >= o.maxSweepBumps {
		if _, err := o.deps.Booker.Transition(ctx, core.TransitionInput{
			BookingUID:     b.UID,
			ToStatus:       "failed",
			ChannelRef:     b.ChannelRef,
			Source:         onchainSource,
			IdempotencyKey: sweepFailedKey(b.UID, b.ChannelRef),
		}); err != nil {
			return fmt.Errorf("sweep: transition failed: %w", err)
		}
		o.log().Error("service: onchain: sweep stuck: exceeded max gas-bump retries", "booking_uid", b.UID, "bumps", bumps)
		o.forgetSweepTx(b.UID)
		return nil
	}

	// The ceiling has to be checked against what the BUMP will bid, not
	// against the market price (G-M4). A replacement must beat what is
	// still pending by the mempool's replacement margin, so the bid is
	// max(market basis, prior fee x 1.125) -- checking the basis meant that
	// on the path where the fee actually escalates, the gate read as
	// satisfied at every step while the bid climbed 1.125^n. The quote is
	// taken for the same (nonce, priorTxHash) pair BatchSweep is about to
	// be called with, so the number gated on is the number paid.
	bumpPrice, err := o.deps.Sweeper.ReplacementGasPrice(ctx, chainID, nonce, txHash)
	if err != nil {
		return fmt.Errorf("sweep: replacement gas price: %w", err)
	}
	if bumpPrice.GreaterThan(policy.GasCeiling) {
		// Wait for gas to come back down rather than bump into a ceiling
		// breach. Not silent: this is the branch that used to be
		// unreachable, and it holds a sweep indefinitely while gas stays
		// high, so it has to be visible in the logs.
		o.log().Info("service: onchain: sweep gas-bump skipped: the replacement bid exceeds GasCeiling",
			"booking_uid", b.UID, "chain_id", chainID, "token", token,
			"replacement_gwei", bumpPrice.String(), "gas_ceiling_gwei", policy.GasCeiling.String())
		return nil
	}
	targets, err := o.sweepTargets(ctx, addrs)
	if err != nil {
		return fmt.Errorf("sweep: resolve targets for gas-bump: %w", err)
	}
	// priorTxHash: whichever hash we just used to check TxIncluded above --
	// the still-live in-memory tracking if this process broadcast it, else
	// the booking's durably persisted ChannelRef (the first-ever broadcast's
	// hash, which survives a restart even though o.sweepTx does not). See
	// core.Sweeper.BatchSweep's doc comment and priorFeeFloor in
	// chains/evm/sweeper.go.
	newTxHash, err := o.deps.Sweeper.BatchSweep(ctx, chainID, token, targets, nonce, txHash)
	if err != nil {
		return fmt.Errorf("sweep: gas-bump rebroadcast: %w", err)
	}
	o.trackSweepTx(b.UID, newTxHash)
	o.bumpSweep(b.UID)
	// Restart the wait: the next bump is due sweepStuckAfter from THIS
	// broadcast, not from whenever the booking last changed status (which a
	// gas-bump deliberately does not do). Without this the retry budget was
	// consumed at the sweep interval -- five bumps in five minutes on a
	// 1-minute interval instead of over 25 (G-M4).
	o.markSweepBroadcast(b.UID)
	return nil
}

func (o *Onchain) trackSweepTx(bookingUID, txHash string) {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	o.sweepTx[bookingUID] = txHash
}

func (o *Onchain) currentSweepTx(bookingUID string) string {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	return o.sweepTx[bookingUID]
}

func (o *Onchain) forgetSweepTx(bookingUID string) {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	delete(o.sweepTx, bookingUID)
	delete(o.sweepBump, bookingUID)
	delete(o.sweepClock, bookingUID)
}

// markSweepBroadcast records that this booking's wait for on-chain inclusion
// starts (or restarts) now -- see the sweepClock field.
func (o *Onchain) markSweepBroadcast(bookingUID string) {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	o.sweepClock[bookingUID] = time.Now()
}

// sweepWaitStart returns when this process last had evidence that the
// booking's wait began. ok=false means this process has no such evidence
// (fresh start, or the booking was broadcast by another replica).
func (o *Onchain) sweepWaitStart(bookingUID string) (time.Time, bool) {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	t, ok := o.sweepClock[bookingUID]
	return t, ok
}

func (o *Onchain) sweepBumpCount(bookingUID string) int {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	return o.sweepBump[bookingUID]
}

func (o *Onchain) bumpSweep(bookingUID string) {
	o.sweepMu.Lock()
	defer o.sweepMu.Unlock()
	o.sweepBump[bookingUID]++
}

// --- lifecycle ---

// Run starts every background job Onchain owns (watcher, pending/confirming
// recheck, deep-reorg recheck, and -- if sweep policies were configured --
// one sweep loop per policy) and blocks until ctx is cancelled. Jobs whose
// dependencies were not wired are skipped with a log line rather than
// failing the whole subsystem (design doc: onchain is opt-in a la carte).
func (o *Onchain) Run(ctx context.Context) error {
	if err := o.deps.validateCore(); err != nil {
		return fmt.Errorf("service: onchain: run: %w", err)
	}
	if err := o.validateAutoCreditCeilings(); err != nil {
		return fmt.Errorf("service: onchain: run: %w", err)
	}
	if err := o.validateReconcileFailureLimits(); err != nil {
		return fmt.Errorf("service: onchain: run: %w", err)
	}
	if err := o.validateTokenPrecision(ctx); err != nil {
		return fmt.Errorf("service: onchain: run: %w", err)
	}
	if err := o.validateInstalledDepositLifecycle(ctx); err != nil {
		return fmt.Errorf("service: onchain: run: %w", err)
	}

	g, ctx := errgroup.WithContext(ctx)

	if o.deps.Reader != nil {
		if o.deps.ReorgRecorder == nil {
			return fmt.Errorf("service: onchain: run: a ChainReader is configured but no ReorgRecorder is -- the reorg detector would then report a confirmed deposit's transaction vanishing only to a log line that goes quiet once the booking ages out of the recheck window, leaving nothing for on-call to act on (G-M8); wire service.WithReorgRecorder(postgres.NewDepositReorgStore(pool)): %w", core.ErrInvalidInput)
		}
		g.Go(func() error {
			return o.runLoop(ctx, onchainJob{
				name:       "onchain_registration_rescan",
				interval:   o.registrationRescanInterval,
				tick:       o.runRegistrationRescansOnce,
				countTicks: true,
			})
		})
		for chainID := range o.chains {
			chainID := chainID
			// name is shared with the LockedJob so both metric families
			// label this job identically (Minor-12).
			g.Go(func() error {
				return o.runLoop(ctx, newWatchLockedJob(chainID, o, o.pool))
			})
		}
		g.Go(func() error {
			return o.runLoop(ctx, onchainJob{
				name:       "onchain_recheck",
				interval:   o.recheckInterval,
				tick:       o.recheckPendingDeposits,
				countTicks: true,
			})
		})
		g.Go(func() error {
			return o.runLoop(ctx, onchainJob{
				name:       "onchain_reorg_recheck",
				interval:   o.reorgRecheckInterval,
				tick:       o.recheckConfirmedDeposits,
				countTicks: true,
			})
		})
	} else {
		o.log().Info("service: onchain: no ChainReader configured, watcher/recheck/reorg jobs skipped (webhook-only ingestion)")
	}

	// Outside the ChainReader branch above: every deployment can create a
	// dead letter (IngestDeposit does), so every deployment must be able to
	// see how many are outstanding.
	g.Go(func() error {
		return o.runLoop(ctx, onchainJob{
			name:       "onchain_dead_letter_backlog",
			interval:   o.deadLetterSampleInterval,
			tick:       o.sampleDeadLetterBacklog,
			countTicks: true,
		})
	})

	if o.deps.Scanner != nil && o.deps.Sweeper != nil && len(o.sweepPolicies) > 0 {
		for _, policy := range o.sweepPolicies {
			policy := policy
			if err := policy.Validate(); err != nil {
				return fmt.Errorf("service: onchain: run: invalid sweep policy: %w", err)
			}
			job := newSweepLockedJob(policy, o, o.pool)
			g.Go(func() error {
				return o.runLoop(ctx, job)
			})
		}
	}

	return g.Wait()
}

// onchainJob is one of the background jobs Run schedules: a name that is
// also its metrics label, a tick interval, and the tick itself.
//
// countTicks exists because two of these jobs are wrapped in a LockedJob,
// which already emits exactly one of JobTickCompleted / JobTickFailed /
// JobTickSkippedLocked per call (see LockedJob.Run's doc comment on not
// double-counting). For the other three -- registration_rescan, recheck and
// reorg_recheck -- nothing did, so those three loops had NO liveness and NO
// failure signal at all, and every error inside them went to a core.Logger
// that is NopLogger() by default (M-9,
// docs/audits/2026-09-03-independent-review/onchain-ops.md). One of the
// three, recheck, is the loop that actually credits pull-path deposits.
type onchainJob struct {
	// name is the job's metrics label. For the LockedJob-wrapped jobs it
	// MUST equal the LockedJob's own name, or the same job appears under two
	// different labels across the job_tick_* and job_panicked_total
	// families (Minor-12) -- newWatchLockedJob/newSweepLockedJob take theirs
	// from here for exactly that reason.
	name     string
	interval time.Duration
	tick     func(context.Context) error
	// countTicks is false when the tick's own wrapper already accounts for
	// the outcome (LockedJob).
	countTicks bool
}

// runLoop mirrors Worker.runLoop's ticker + ctx.Done() exit convention,
// including its panic recovery (I-M9, d-tamper handoff C-M7 part 3): none of
// this Onchain's five jobs (registration_rescan, watch, recheck,
// reorg_recheck, sweep) route through service.Worker's runLoop -- Onchain
// keeps its own copy -- so without a recover here a single tick's panic
// (e.g. a ChainReader/ChainScanner/Sweeper implementation bug) propagated
// straight through errgroup.Wait and out of Run, taking the whole process
// down with it.
func (o *Onchain) runLoop(ctx context.Context, j onchainJob) error {
	if j.interval <= 0 {
		o.log().Warn("service: onchain: skipping job: interval is non-positive", "job", j.name)
		<-ctx.Done()
		return nil
	}
	ticker := time.NewTicker(j.interval)
	defer ticker.Stop()

	o.log().Info("service: onchain: started", "job", j.name, "interval", j.interval.String())
	for {
		select {
		case <-ctx.Done():
			o.log().Info("service: onchain: stopped", "job", j.name)
			return nil
		case <-ticker.C:
			o.safeRunTick(ctx, j)
		}
	}
}

// safeRunTick executes one tick, recovering any panic so a single onchain job
// tick cannot take down the whole process, and accounting for the outcome
// unless the tick's own wrapper already does (onchainJob.countTicks).
//
// JobPanicked is emitted for EVERY job, counted or not: a panic inside a
// LockedJob's fn unwinds through Run before it can account for anything, so
// this is the only layer that sees it. A counted job's panic also counts as
// a failed tick -- a tick that panicked did not complete, and an alert built
// on job_tick_completed staying flat must not read a panicking loop as
// merely quiet.
func (o *Onchain) safeRunTick(ctx context.Context, j onchainJob) {
	defer func() {
		if r := recover(); r != nil {
			o.log().Error("service: onchain: job panicked",
				"job", j.name,
				"panic", fmt.Sprintf("%v", r),
				"stack", string(debug.Stack()),
			)
			o.metrics().JobPanicked(j.name)
			if j.countTicks {
				o.metrics().JobTickFailed(j.name)
			}
		}
	}()
	err := j.tick(ctx)
	if err != nil {
		o.log().Error("service: onchain: job tick failed", "job", j.name, "error", err)
	}
	if !j.countTicks {
		return
	}
	if err != nil {
		o.metrics().JobTickFailed(j.name)
		return
	}
	o.metrics().JobTickCompleted(j.name)
}

// newSweepLockedJob wraps one policy's sweepTick in a per-chain advisory
// lock, so the same chain's sweep never runs concurrently across replicas
// (design doc §4 "全局单飞"). The lock is scoped to the chain, NOT to
// (chain,token): every token on a given chain shares the same signer EOA
// (core.Sweeper.NextNonce is per-(chainID, signerAddress), see
// chains/evm/sweeper.go), so two tokens' sweepTicks racing on that one
// nonce sequence would both observe the same "next" nonce, broadcast two
// txs at the same nonce, and have one silently supersede the other (M2:
// the stuck loser then gas-bumps into ErrConflict/failed for no on-chain
// reason). Serializing per-chain closes that race; per-token locking would
// only be safe if the signer used one EOA per token, which it does not. A
// per-chain lock is still sufficient headroom for multi-chain deployments
// (different chains never share a nonce space).
// newWatchLockedJob wraps one chain's forward scan in a per-chain advisory
// lock, the same shape newSweepLockedJob already used for sweeps
// (concurrency.md B-m7 -- the watcher was a bare runLoop).
//
// Two reasons, in order of weight. First, correctness of the cursor: every
// replica read the cursor, scanned, and wrote back what IT had reached, so a
// slow replica could drag the cursor backwards -- and, now that a cursor
// held still is how I-52 refuses to lose a deposit, a concurrent write is
// how that refusal gets undone. (The storage layer enforces monotonicity
// too, as of the same fix; these are belt and braces on purpose.) Second,
// cost: K replicas meant K times the eth_getLogs volume and K concurrent
// IngestDeposit calls contending on the same idempotency keys, all to
// produce one booking.
//
// Failing to acquire the lock skips the tick, which is the right semantics
// for a scan: the holder is doing the work, and the cursor tells the next
// tick where to resume.
func newWatchLockedJob(chainID int64, o *Onchain, pool *pgxpool.Pool) onchainJob {
	name := fmt.Sprintf("onchain_watch:%d", chainID)
	lj := NewLockedJob(name, func(ctx context.Context) error {
		return o.scanChainOnce(ctx, chainID)
	}, pool, o.deps.Logger, o.deps.Metrics)
	return onchainJob{
		name:     name,
		interval: o.watchInterval,
		tick:     lj.Run,
		// LockedJob.Run accounts for the tick itself.
		countTicks: false,
	}
}

func newSweepLockedJob(policy core.SweepPolicy, o *Onchain, pool *pgxpool.Pool) onchainJob {
	// The LockedJob's name is also its advisory-lock key
	// (advisoryLockKey("job:"+name)), so it is deliberately NOT renamed to
	// the "onchain_sweep" prefix the docs would prefer: two releases running
	// side by side during a rolling deploy would then take DIFFERENT locks
	// and broadcast two transactions at the same signer nonce. The label is
	// documented as-is in docs/RUNBOOK.md §14 instead (Minor-12).
	name := fmt.Sprintf("sweep:%d", policy.ChainID)
	lj := NewLockedJob(name, func(ctx context.Context) error {
		return o.sweepTick(ctx, policy)
	}, pool, o.deps.Logger, o.deps.Metrics)
	return onchainJob{
		name:       name,
		interval:   policy.Interval,
		tick:       lj.Run,
		countTicks: false,
	}
}
