package service_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/postgrestest"
	"github.com/azex-ai/ledger/postgres"
	"github.com/azex-ai/ledger/presets"
	"github.com/azex-ai/ledger/service"
)

// Real CREATE2 fingerprint (see core/create2_test.go's ground-truth vectors)
// -- any valid 20/32-byte hex pair works here, only used for deterministic
// address derivation, not verified against a real deployment in these tests.
const (
	itFactory  = "0x6CE5E7A510C693E1E4FC032d8De0c394C9C1A323"
	itInitHash = "0x2ef28d391fa40901fc8c61168ece13f5247e49e87925cd7f617262b9231b9ece"
)

// testTxComposer implements service.TxComposer by hand-rolling the same
// begin/bind/commit sequence (*ledger.Service).RunInTx performs -- service/'s
// own tests cannot reach into the root `ledger` package's Service type
// without contriving a dependency (ledger.go imports service; see
// onchain.go's TxComposer doc comment for why the port exists at all), so
// this mirrors it directly against the two postgres stores under test.
type testTxComposer struct {
	pool         *pgxpool.Pool
	bookingStore *postgres.BookingStore
	ledgerStore  *postgres.LedgerStore
}

// AuthorizeTemplate mirrors (*ledger.Service).AuthorizeTemplate against the
// same *postgres.LedgerStore under test -- these tests use no Attestor, so
// this always returns an AuthorizedJournal with
// core.AuthStatusUnsignedNoAttestor, exercising exactly the path
// postDepositConfirmedJournal takes in every deployment that has not
// configured signing (design doc §7.5's expand-safe default).
func (c *testTxComposer) AuthorizeTemplate(ctx context.Context, templateCode string, params core.TemplateParams) (core.AuthorizedJournal, error) {
	input, err := c.ledgerStore.RenderTemplate(ctx, templateCode, params)
	if err != nil {
		return core.AuthorizedJournal{}, err
	}
	return c.ledgerStore.Authorize(ctx, *input)
}

func (c *testTxComposer) RunInTx(ctx context.Context, fn func(ctx context.Context, booker core.Booker, journals core.JournalWriter) error) error {
	tx, err := c.pool.Begin(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()
	if err := fn(ctx, c.bookingStore.WithDB(tx), c.ledgerStore.WithDB(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	return nil
}

// --- fakes for the chain-facing ports (per task instructions: hand-written
// fakes for ChainReader/ChainScanner/Sweeper, real Postgres for everything
// else -- no mocked DB) ---

type fakeChainReader struct {
	mu       sync.Mutex
	included map[string]bool // key: "chainID:txHash"
	latest   map[int64]int64 // key: chainID -- see setLatestBlock
	// sightings is what FetchDeposits returns per chain (see setSightings),
	// and fetchCalls records every window it was asked to scan.
	sightings  map[int64][]core.DepositSighting
	fetchCalls []fakeFetchCall
	fetchErr   error
	// includedErr, when set for a (chain, tx), makes TxIncluded fail rather
	// than answer -- the case that must never be read as "not on chain".
	includedErr map[string]error
	// latestErr, when set for a chain, makes LatestBlock fail -- see
	// setLatestBlockErr.
	latestErr map[int64]error
}

type fakeFetchCall struct {
	chainID   int64
	fromBlock int64
	toBlock   int64
	addresses []string
}

func newFakeChainReader() *fakeChainReader {
	return &fakeChainReader{
		included:    make(map[string]bool),
		latest:      make(map[int64]int64),
		sightings:   make(map[int64][]core.DepositSighting),
		includedErr: make(map[string]error),
		latestErr:   make(map[int64]error),
	}
}

func (f *fakeChainReader) LatestBlock(ctx context.Context, chainID int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.latestErr[chainID]; err != nil {
		return 0, err
	}
	return f.latest[chainID], nil // 0 (map zero value) unless setLatestBlock was called
}

// setFetchErr makes FetchDeposits fail -- the eth_getLogs outage that must
// leave a legitimate deposit exactly where it is (neither credited nor
// parked for review) now that the recheck loop re-reads the chain before
// crediting.
func (f *fakeChainReader) setFetchErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchErr = err
}

// setLatestBlockErr makes LatestBlock fail for chainID -- the RPC-provider
// outage that is the single most common watcher stall, and the one
// chain_cursor_lag_blocks structurally cannot report (M-8): the lag can only
// be computed once the tip is known.
func (f *fakeChainReader) setLatestBlockErr(chainID int64, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.latestErr[chainID] = err
}

// setLatestBlock drives the recheck loop's confirmations math
// (latest - booking's stored BlockNumber + 1) against a specific chain head
// -- see TestOnchain_RecheckPendingDeposits_HonorsRealBlockNumber, which
// needs a real, controllable head to pin the C1 regression (recheck must
// derive confirmations from the booking's actual stored BlockNumber, not
// silently treat every deposit as already past its confirmation threshold).
func (f *fakeChainReader) setLatestBlock(chainID, block int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.latest[chainID] = block
}

// FetchDeposits returns whatever setSightings seeded for chainID and records
// the window it was asked about.
//
// It used to return (nil, nil) unconditionally, which meant the entire pull
// ingestion path -- scanChainOnce's loop, its cursor semantics, its failure
// handling -- was never executed by any test: deleting the loop outright left
// the suite green (onchain-money-path.md Critical #1, test-credibility.md's
// hand-off). The G-C1 and G-M2 pins below need it to actually produce
// sightings and to expose the block range it was given.
func (f *fakeChainReader) FetchDeposits(ctx context.Context, chainID, fromBlock, toBlock int64, addresses []string) ([]core.DepositSighting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCalls = append(f.fetchCalls, fakeFetchCall{chainID: chainID, fromBlock: fromBlock, toBlock: toBlock, addresses: addresses})
	if f.fetchErr != nil {
		return nil, f.fetchErr
	}
	return f.sightings[chainID], nil
}

// setSightings makes chainID's next FetchDeposits return sightings.
func (f *fakeChainReader) setSightings(chainID int64, sightings ...core.DepositSighting) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sightings == nil {
		f.sightings = make(map[int64][]core.DepositSighting)
	}
	f.sightings[chainID] = sightings
}

func (f *fakeChainReader) fetchWindows() []fakeFetchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeFetchCall, len(f.fetchCalls))
	copy(out, f.fetchCalls)
	return out
}

func (f *fakeChainReader) TxIncluded(ctx context.Context, chainID int64, txHash string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.includedErr[chainTxKey(chainID, txHash)]; err != nil {
		return false, err
	}
	return f.included[chainTxKey(chainID, txHash)], nil
}

// setIncludedErr makes TxIncluded FAIL for (chainID, txHash) rather than
// answer. Passing nil clears it. An erroring inclusion check is the case that
// must never be read as "the tx is gone" -- see
// TestOnchain_Recheck_TxIncludedErrorIsNotEvidence.
func (f *fakeChainReader) setIncludedErr(chainID int64, txHash string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.includedErr, chainTxKey(chainID, txHash))
		return
	}
	f.includedErr[chainTxKey(chainID, txHash)] = err
}

func (f *fakeChainReader) setIncluded(chainID int64, txHash string, included bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.included[chainTxKey(chainID, txHash)] = included
}

func chainTxKey(chainID int64, txHash string) string {
	return decimal.NewFromInt(chainID).String() + ":" + txHash
}

type fakeChainScanner struct {
	balances map[string]decimal.Decimal
	// unreadable lists addresses ScanBalances should report as unreadable
	// (excluded from the returned map) rather than a genuine zero -- see
	// TestSweepTick_UnreadableAddressDoesNotBlockReadableAddresses (m-10).
	unreadable map[string]bool
}

func (f *fakeChainScanner) ScanBalances(ctx context.Context, chainID int64, token string, addresses []string) (map[string]decimal.Decimal, []string, error) {
	out := make(map[string]decimal.Decimal)
	var unreadable []string
	for _, a := range addresses {
		if f.unreadable[a] {
			unreadable = append(unreadable, a)
			continue
		}
		if b, ok := f.balances[a]; ok {
			out[a] = b
		}
	}
	return out, unreadable, nil
}

type fakeSweeper struct {
	mu            sync.Mutex
	nonceSeq      uint64
	nextNonceCall int
	gasPrice      decimal.Decimal
	batchSweeps   []fakeBatchSweepCall
	txHashSeq     int
	batchSweepErr error
	// txHashes[i] is the hash BatchSweep returned for call i, so a pin can
	// assert that the NEXT call's priorTxHash is that exact value (G-M10).
	txHashes []string
	// replacementGasPrice overrides what ReplacementGasPrice quotes; zero
	// means "same as the market price". replacementQuotes records every
	// (nonce, priorTxHash) it was asked about, so a pin can assert the
	// ceiling was checked against the pair BatchSweep is then called with.
	replacementGasPrice decimal.Decimal
	replacementQuotes   []fakeReplacementQuoteCall
}

type fakeReplacementQuoteCall struct {
	chainID     int64
	nonce       uint64
	priorTxHash string
}

func (f *fakeSweeper) lastTxHash(t *testing.T, call int) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Greater(t, len(f.txHashes), call, "BatchSweep call %d has not happened", call)
	return f.txHashes[call]
}

type fakeBatchSweepCall struct {
	chainID     int64
	token       string
	targets     []core.SweepTarget
	nonce       uint64
	priorTxHash string
}

// NextNonce models PendingNonceAt: it reports the signer EOA's next unused
// nonce and does NOT consume it. Only a broadcast does (see BatchSweep) --
// the previous fake incremented on every read, which made "this nonce is
// already spent on chain" inexpressible and so left G-M5's orphaned-broadcast
// path untestable.
func (f *fakeSweeper) NextNonce(ctx context.Context, chainID int64) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextNonceCall++
	return f.nonceSeq, nil
}

func (f *fakeSweeper) BatchSweep(ctx context.Context, chainID int64, token string, targets []core.SweepTarget, nonce uint64, priorTxHash string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.batchSweepErr != nil {
		return "", f.batchSweepErr
	}
	f.txHashSeq++
	f.batchSweeps = append(f.batchSweeps, fakeBatchSweepCall{chainID, token, targets, nonce, priorTxHash})
	f.txHashes = append(f.txHashes, "0xsweep"+decimal.NewFromInt(int64(f.txHashSeq)).String())
	// A broadcast consumes the nonce it used: the signer EOA's pending nonce
	// moves past it, which is exactly how advanceSweep detects that an
	// earlier broadcast happened whose tx hash was lost (G-M5).
	if nonce >= f.nonceSeq {
		f.nonceSeq = nonce + 1
	}
	return "0xsweep" + decimal.NewFromInt(int64(f.txHashSeq)).String(), nil
}

func (f *fakeSweeper) GasPrice(ctx context.Context, chainID int64) (decimal.Decimal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gasPrice, nil
}

// ReplacementGasPrice models what a real adapter bids on a gas-bump:
// max(market basis, prior fee x replacement margin), i.e. a number the
// market price alone does not bound. replacementGasPrice, when set,
// substitutes that escalated quote so a pin can put it above GasCeiling
// while the market price stays comfortably below it -- the exact
// configuration under which the ceiling used to be checked against the
// wrong quantity (G-M4).
func (f *fakeSweeper) ReplacementGasPrice(ctx context.Context, chainID int64, signerNonce uint64, priorTxHash string) (decimal.Decimal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replacementQuotes = append(f.replacementQuotes, fakeReplacementQuoteCall{chainID, signerNonce, priorTxHash})
	if f.replacementGasPrice.IsPositive() {
		return f.replacementGasPrice, nil
	}
	return f.gasPrice, nil
}

func (f *fakeSweeper) replacementQuoteCalls() []fakeReplacementQuoteCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]fakeReplacementQuoteCall, len(f.replacementQuotes))
	copy(out, f.replacementQuotes)
	return out
}

// fakeDepositConfirmer implements service.DepositConfirmer for the M3
// reconciliation gate tests (design doc §9.3). Each (chainID, txHash,
// txLogSeq) must be explicitly seeded via set -- an unseeded key returns
// included=false, matching "this second source has no idea about this
// transfer," which is exactly the disagreement reviewGate must catch.
type fakeDepositConfirmer struct {
	mu        sync.Mutex
	responses map[string]fakeConfirmResponse
	calls     int
}

type fakeConfirmResponse struct {
	amount   decimal.Decimal
	included bool
}

func newFakeDepositConfirmer() *fakeDepositConfirmer {
	return &fakeDepositConfirmer{responses: make(map[string]fakeConfirmResponse)}
}

func confirmKey(chainID int64, txHash string, txLogSeq int32) string {
	return fmt.Sprintf("%d:%s:%d", chainID, txHash, txLogSeq)
}

func (f *fakeDepositConfirmer) set(chainID int64, txHash string, txLogSeq int32, amount decimal.Decimal, included bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses[confirmKey(chainID, txHash, txLogSeq)] = fakeConfirmResponse{amount: amount, included: included}
}

func (f *fakeDepositConfirmer) ConfirmDeposit(ctx context.Context, chainID int64, txHash string, txLogSeq int32) (decimal.Decimal, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	r, ok := f.responses[confirmKey(chainID, txHash, txLogSeq)]
	if !ok {
		return decimal.Zero, false, nil
	}
	return r.amount, r.included, nil
}

// flakyBooker wraps the real postgres BookingStore so a single Transition can
// be made to fail on demand. Everything else goes to the real store: the
// point of the G-M5 pin is what the ORCHESTRATION does after a broadcast
// succeeded and its persistence did not, so the persistence has to be real
// right up to the injected failure.
type flakyBooker struct {
	core.Booker
	mu sync.Mutex
	// failTransitionTo makes the next Transition to that status fail once.
	failTransitionTo core.Status
	failErr          error
}

func (b *flakyBooker) Transition(ctx context.Context, input core.TransitionInput) (*core.Event, error) {
	b.mu.Lock()
	if b.failTransitionTo != "" && input.ToStatus == b.failTransitionTo {
		b.failTransitionTo = ""
		err := b.failErr
		b.mu.Unlock()
		return nil, err
	}
	b.mu.Unlock()
	return b.Booker.Transition(ctx, input)
}

func (b *flakyBooker) failNextTransition(to core.Status, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failTransitionTo, b.failErr = to, err
}

// --- test harness ---

type onchainHarness struct {
	svc        *service.Onchain
	classes    *postgres.ClassificationStore
	bookings   *postgres.BookingStore
	currencies *postgres.CurrencyStore

	reader      *fakeChainReader
	scanner     *fakeChainScanner
	sweeper     *fakeSweeper
	deadLetters *postgres.IngestDeadLetterStore
	reorgs      *postgres.DepositReorgStore
	booker      *flakyBooker
	cursors     *postgres.ChainCursorStore
	metrics     *recordingOnchainMetrics
	log         core.Logger
	deps        service.OnchainDeps

	// pool is the raw connection, for tests that need to assert DB state no
	// store interface exposes (e.g. events.journal_id cross-links, I-21).
	pool *pgxpool.Pool
}

// recordingOnchainMetrics captures the onchain-specific counters this test
// file's fixtures care about, falling through to core.NoopMetrics for
// everything else -- see core/metrics_embed_test.go's embedding pattern.
type recordingOnchainMetrics struct {
	core.NoopMetrics
	mu                     sync.Mutex
	sweepAddressUnreadable []sweepAddressUnreadableCall
	deadLettered           []deadLetteredCall
	deadLetterBacklog      []deadLetterBacklogCall
	cursorLag              []cursorGaugeCall
	cursorAdvanceAge       []cursorAgeCall
	orphanedBroadcasts     []int64
	reviewRequired         []string
	reorgsDetected         []int64
	jobTicksCompleted      map[string]int
	jobTicksFailed         map[string]int
	jobTicksSkipped        map[string]int
}

type sweepAddressUnreadableCall struct {
	chainID int64
	count   int
}

type deadLetteredCall struct {
	chainID int64
	reason  string
}

type deadLetterBacklogCall struct {
	count     int64
	oldestAge time.Duration
}

type cursorGaugeCall struct {
	chainID int64
	lag     int64
}

type cursorAgeCall struct {
	chainID int64
	age     time.Duration
}

func (m *recordingOnchainMetrics) SweepAddressUnreadable(chainID int64, count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepAddressUnreadable = append(m.sweepAddressUnreadable, sweepAddressUnreadableCall{chainID, count})
}

func (m *recordingOnchainMetrics) DepositReviewRequired(chainID int64, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reviewRequired = append(m.reviewRequired, reason)
}

func (m *recordingOnchainMetrics) reviewReasons() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.reviewRequired...)
}

func (m *recordingOnchainMetrics) DepositIngestDeadLettered(chainID int64, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deadLettered = append(m.deadLettered, deadLetteredCall{chainID, reason})
}

func (m *recordingOnchainMetrics) DeadLetterBacklog(count int64, oldestAge time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deadLetterBacklog = append(m.deadLetterBacklog, deadLetterBacklogCall{count, oldestAge})
}

func (m *recordingOnchainMetrics) ChainCursorLag(chainID, lagBlocks int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cursorLag = append(m.cursorLag, cursorGaugeCall{chainID, lagBlocks})
}

func (m *recordingOnchainMetrics) ChainCursorAdvanceAge(chainID int64, age time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cursorAdvanceAge = append(m.cursorAdvanceAge, cursorAgeCall{chainID, age})
}

func (m *recordingOnchainMetrics) SweepOrphanedBroadcast(chainID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.orphanedBroadcasts = append(m.orphanedBroadcasts, chainID)
}

func (m *recordingOnchainMetrics) DepositReorgDetected(chainID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reorgsDetected = append(m.reorgsDetected, chainID)
}

func (m *recordingOnchainMetrics) JobTickCompleted(job string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobTicksCompleted == nil {
		m.jobTicksCompleted = map[string]int{}
	}
	m.jobTicksCompleted[job]++
}

func (m *recordingOnchainMetrics) JobTickSkippedLocked(job string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobTicksSkipped == nil {
		m.jobTicksSkipped = map[string]int{}
	}
	m.jobTicksSkipped[job]++
}

func (m *recordingOnchainMetrics) skippedCount(job string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobTicksSkipped[job]
}

// ticked reports whether every job has finished a tick, either way.
func (m *recordingOnchainMetrics) ticked(jobs ...string) func() bool {
	return func() bool {
		completed, failed := m.tickCounts()
		for _, job := range jobs {
			if completed[job]+failed[job] == 0 {
				return false
			}
		}
		return true
	}
}

func (m *recordingOnchainMetrics) JobTickFailed(job string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.jobTicksFailed == nil {
		m.jobTicksFailed = map[string]int{}
	}
	m.jobTicksFailed[job]++
}

// snapshots taken under the lock -- the Run-driven pins read these while the
// background jobs are still ticking.
func (m *recordingOnchainMetrics) deadLetteredCalls() []deadLetteredCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]deadLetteredCall(nil), m.deadLettered...)
}

func (m *recordingOnchainMetrics) backlogCalls() []deadLetterBacklogCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]deadLetterBacklogCall(nil), m.deadLetterBacklog...)
}

func (m *recordingOnchainMetrics) cursorAgeCalls() []cursorAgeCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cursorAgeCall(nil), m.cursorAdvanceAge...)
}

func (m *recordingOnchainMetrics) cursorLagCalls() []cursorGaugeCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]cursorGaugeCall(nil), m.cursorLag...)
}

func (m *recordingOnchainMetrics) reorgDetections() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.reorgsDetected)
}

func (m *recordingOnchainMetrics) orphanedBroadcastCalls() []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int64(nil), m.orphanedBroadcasts...)
}

func (m *recordingOnchainMetrics) tickCounts() (completed, failed map[string]int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	completed, failed = map[string]int{}, map[string]int{}
	for k, v := range m.jobTicksCompleted {
		completed[k] = v
	}
	for k, v := range m.jobTicksFailed {
		failed[k] = v
	}
	return completed, failed
}

// setupOnchain wires a service.Onchain against a fresh per-test
// Postgres database, seeding one currency per code in currencyCodes.
func setupOnchain(t *testing.T, chains core.ChainSet, currencyCodes []string, opts ...service.OnchainOption) *onchainHarness {
	t.Helper()
	return setupOnchainOn(t, postgrestest.SetupDB(t), chains, currencyCodes, opts...)
}

// setupOnchainOn is setupOnchain on a database the caller chose.
func setupOnchainOn(t *testing.T, pool *pgxpool.Pool, chains core.ChainSet, currencyCodes []string, opts ...service.OnchainOption) *onchainHarness {
	t.Helper()
	ctx := context.Background()

	classStore := postgres.NewClassificationStore(pool)
	tmplStore := postgres.NewTemplateStore(pool)
	require.NoError(t, presets.InstallCryptoDepositBundle(ctx, classStore, classStore, tmplStore))

	currencyStore := postgres.NewCurrencyStore(pool)
	for _, code := range currencyCodes {
		_, err := currencyStore.CreateCurrency(ctx, core.CurrencyInput{Code: code, Name: code, Exponent: 18})
		require.NoError(t, err)
	}

	bookingStore := postgres.NewBookingStore(pool)
	ledgerStore := postgres.NewLedgerStore(pool)

	reader := newFakeChainReader()
	scanner := &fakeChainScanner{balances: make(map[string]decimal.Decimal)}
	sweeper := &fakeSweeper{gasPrice: decimal.NewFromInt(1)}
	deadLetters := postgres.NewIngestDeadLetterStore(pool)
	reorgs := postgres.NewDepositReorgStore(pool)
	cursors := postgres.NewChainCursorStore(pool)
	booker := &flakyBooker{Booker: bookingStore}
	metrics := &recordingOnchainMetrics{}

	deps := service.OnchainDeps{
		Registry:            postgres.NewDepositAddressStore(pool),
		Cursors:             cursors,
		Booker:              booker,
		BookingReader:       bookingStore,
		Journals:            ledgerStore,
		TxComposer:          &testTxComposer{pool: pool, bookingStore: bookingStore, ledgerStore: ledgerStore},
		Reader:              reader,
		RegistrationRescans: postgres.NewRegistrationRescanStore(pool),
		Scanner:             scanner,
		Sweeper:             sweeper,
		DeadLetters:         deadLetters,
		ReorgRecorder:       reorgs,
		Currencies:          currencyStore,
		Classifications:     classStore,
		Metrics:             metrics,
		Logger:              newRecordingServiceLogger(),
	}
	// WithPool first, so a caller-supplied option can still override it:
	// the advisory-lock single-flight around the watch and sweep jobs is
	// part of what these tests exercise (B-m7), and ledger.EnableOnchain
	// wires a pool too.
	onchain := service.NewOnchain(deps, chains, append([]service.OnchainOption{service.WithPool(pool)}, opts...)...)

	return &onchainHarness{
		svc:         onchain,
		classes:     classStore,
		bookings:    bookingStore,
		currencies:  currencyStore,
		reader:      reader,
		scanner:     scanner,
		sweeper:     sweeper,
		deadLetters: deadLetters,
		reorgs:      reorgs,
		booker:      booker,
		cursors:     cursors,
		metrics:     metrics,
		log:         deps.Logger,
		deps:        deps,
		pool:        pool,
	}
}

// rewire builds a second service.Onchain over the SAME database and the same
// dependencies but a different ChainSet -- what a config change plus a
// restart looks like to already-persisted bookings (G-M6).
func (h *onchainHarness) rewire(t *testing.T, chains core.ChainSet, opts ...service.OnchainOption) *service.Onchain {
	t.Helper()
	return service.NewOnchain(h.deps, chains, append([]service.OnchainOption{service.WithPool(h.pool)}, opts...)...)
}

func (h *onchainHarness) classificationUID(t *testing.T, code string) string {
	t.Helper()
	c, err := h.classes.GetByCode(context.Background(), code)
	require.NoError(t, err)
	return c.UID
}

func chainSetWithToken(chainID int64, token, currencyCode string, confirmations int32) core.ChainSet {
	return core.ChainSet{
		chainID: {
			ChainID:       chainID,
			Confirmations: confirmations,
			Factory:       itFactory,
			InitHash:      itInitHash,
			CreditTokens:  map[string]core.TokenConfig{token: {TokenAddress: token, CurrencyCode: currencyCode}},
			SweepTokens:   map[string]core.TokenConfig{token: {TokenAddress: token, CurrencyCode: currencyCode}},
		},
	}
}

// chainSetWithCeilings mirrors chainSetWithToken but also wires the M3
// compensating-control ceilings (design doc §9.2/§9.3) onto the credit
// token's config -- zero disables the corresponding gate, same as
// chainSetWithToken's implicit zero-value defaults.
func chainSetWithCeilings(chainID int64, token, currencyCode string, confirmations int32, autoCreditCeiling, reconcileCeiling decimal.Decimal) core.ChainSet {
	return core.ChainSet{
		chainID: {
			ChainID:       chainID,
			Confirmations: confirmations,
			Factory:       itFactory,
			InitHash:      itInitHash,
			CreditTokens: map[string]core.TokenConfig{
				token: {
					TokenAddress:      token,
					CurrencyCode:      currencyCode,
					AutoCreditCeiling: autoCreditCeiling,
					ReconcileCeiling:  reconcileCeiling,
				},
			},
			SweepTokens: map[string]core.TokenConfig{token: {TokenAddress: token, CurrencyCode: currencyCode}},
		},
	}
}

// chainSetWithReconcileFailureLimit mirrors chainSetWithCeilings but also
// sets TokenConfig.ReconcileFailureLimit (mi5 fix,
// docs/bugs/2026-07-11-m3-security-review.md) -- the number of consecutive
// DepositConfirmer.ConfirmDeposit errors reviewGate tolerates before
// escalating a stuck confirming deposit to review.
func chainSetWithReconcileFailureLimit(chainID int64, token, currencyCode string, confirmations int32, reconcileCeiling decimal.Decimal, reconcileFailureLimit int32) core.ChainSet {
	return core.ChainSet{
		chainID: {
			ChainID:       chainID,
			Confirmations: confirmations,
			Factory:       itFactory,
			InitHash:      itInitHash,
			CreditTokens: map[string]core.TokenConfig{
				token: {
					TokenAddress:          token,
					CurrencyCode:          currencyCode,
					ReconcileCeiling:      reconcileCeiling,
					ReconcileFailureLimit: reconcileFailureLimit,
				},
			},
			SweepTokens: map[string]core.TokenConfig{token: {TokenAddress: token, CurrencyCode: currencyCode}},
		},
	}
}

// --- EnsureDepositAddress ---

func TestOnchain_EnsureDepositAddress_Idempotent(t *testing.T) {
	chains := chainSetWithToken(1, "0xusdttoken", "USDT-ensure", 2)
	h := setupOnchain(t, chains, []string{"USDT-ensure"})
	ctx := context.Background()

	da1, err := h.svc.EnsureDepositAddress(ctx, 7001)
	require.NoError(t, err)

	expected, err := core.DeriveDepositAddress(itFactory, itInitHash, 7001)
	require.NoError(t, err)
	assert.Equal(t, expected, da1.Address)

	da2, err := h.svc.EnsureDepositAddress(ctx, 7001)
	require.NoError(t, err)
	assert.Equal(t, da1.UID, da2.UID)
	assert.Equal(t, da1.Address, da2.Address)
}

// --- IngestDeposit: full lifecycle, dual-path idempotency, dead-letter ---

func TestOnchain_IngestDeposit_FullLifecycle(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-lifecycle", 2)
	h := setupOnchain(t, chains, []string{"USDT-lifecycle"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7101)
	require.NoError(t, err)

	sighting := core.DepositSighting{
		ChainID:       chainID,
		TxHash:        "0xtx1",
		TxLogSeq:      0,
		Token:         token,
		From:          "0xsender",
		To:            da.Address,
		Amount:        decimal.RequireFromString("100"),
		Confirmations: 0,
		BlockNumber:   100,
	}

	booking, err := h.svc.IngestDeposit(ctx, sighting)
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("confirming"), booking.Status)
	assert.Equal(t, da.AccountHolder, booking.AccountHolder)

	// Re-observing the SAME sighting (e.g. watcher re-scanning an overlapping
	// block range) must be a pure idempotent no-op -- no error, no duplicate
	// booking, status unchanged.
	replay, err := h.svc.IngestDeposit(ctx, sighting)
	require.NoError(t, err)
	assert.Equal(t, booking.UID, replay.UID)
	assert.Equal(t, core.Status("confirming"), replay.Status)

	// A second, distinct Transfer log within the SAME tx (different
	// txlog_seq) must NOT collide with the first -- proves the idempotency
	// key is keyed on txlog_seq, not just (chain_id, tx_hash).
	sighting2 := sighting
	sighting2.TxLogSeq = 1
	sighting2.Amount = decimal.RequireFromString("50")
	booking2, err := h.svc.IngestDeposit(ctx, sighting2)
	require.NoError(t, err)
	assert.NotEqual(t, booking.UID, booking2.UID)

	// Now the same underlying transfer (chain_id, tx_hash, txlog_seq
	// unchanged) is re-observed with enough confirmations to confirm --
	// stable identity fields (amount/token/block_number) are unchanged,
	// proving watcher-vs-webhook re-derivation of the same sighting never
	// spuriously ErrConflicts.
	sighting.Confirmations = 5
	confirmed, err := h.svc.IngestDeposit(ctx, sighting)
	require.NoError(t, err)
	assert.Equal(t, booking.UID, confirmed.UID)
	assert.Equal(t, core.Status("confirmed"), confirmed.Status)
	assert.NotEmpty(t, confirmed.JournalUID)
}

// TestOnchain_IngestDeposit_TxHashCaseIsNormalized is the M-4 regression: the
// watcher path emits lowercase tx hashes, but a webhook producer may push the
// same transfer with a mixed/upper-case hash. Both must resolve to the same
// booking. Before tx_hash was normalized at the boundary (like Token and To),
// "0xAB…" and "0xab…" derived different idempotency keys and the same on-chain
// transfer booked twice.
func TestOnchain_IngestDeposit_TxHashCaseIsNormalized(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-txcase", 2)
	h := setupOnchain(t, chains, []string{"USDT-txcase"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7301)
	require.NoError(t, err)

	lower := core.DepositSighting{
		ChainID: chainID, TxHash: "0xabcdef0123456789", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"), BlockNumber: 300,
	}
	first, err := h.svc.IngestDeposit(ctx, lower)
	require.NoError(t, err)
	require.NotNil(t, first)

	// Same transfer, tx hash upper-cased (as a different producer might emit).
	upper := lower
	upper.TxHash = "0xABCDEF0123456789"
	second, err := h.svc.IngestDeposit(ctx, upper)
	require.NoError(t, err, "an upper-cased tx hash for the same transfer must not ErrConflict")
	require.NotNil(t, second)
	assert.Equal(t, first.UID, second.UID, "the same transfer must not book twice under different tx_hash casing")
}

func TestOnchain_IngestDeposit_ConflictingPayloadIsDeadLettered(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-deadletter", 2)
	h := setupOnchain(t, chains, []string{"USDT-deadletter"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7201)
	require.NoError(t, err)

	sightingA := core.DepositSighting{
		ChainID: chainID, TxHash: "0xtxconflict", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"), BlockNumber: 200,
	}
	_, err = h.svc.IngestDeposit(ctx, sightingA)
	require.NoError(t, err)

	// Simulate a normalization bug: the SAME identity (chain/tx/txlog_seq)
	// observed with a DIFFERENT amount -- CreateBooking's idempotency check
	// must reject this as ErrConflict, and it must be dead-lettered rather
	// than silently retried or swallowed (design doc §6).
	sightingB := sightingA
	sightingB.Amount = decimal.RequireFromString("999")

	_, err = h.svc.IngestDeposit(ctx, sightingB)
	require.Error(t, err)
	assert.ErrorIs(t, err, core.ErrConflict)

	letters, _, err := h.deadLetters.ListDeadLetters(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, 1, countByTxHash(letters, "0xtxconflict"))

	// Repeating the exact same conflicting call must still error every time
	// (never silently swallowed) but must not spam the dead letter table
	// (RecordDeadLetter is idempotent on idempotency_key).
	_, err = h.svc.IngestDeposit(ctx, sightingB)
	require.Error(t, err)
	letters, _, err = h.deadLetters.ListDeadLetters(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, 1, countByTxHash(letters, "0xtxconflict"))
}

func countByTxHash(letters []core.IngestDeadLetter, txHash string) int {
	n := 0
	for _, l := range letters {
		if l.TxHash == txHash {
			n++
		}
	}
	return n
}

func TestOnchain_IngestDeposit_IgnoresNonWhitelistedTokenAndUnregisteredAddress(t *testing.T) {
	const chainID = int64(1)
	chains := chainSetWithToken(chainID, "0xusdttoken", "USDT-ignore", 2)
	h := setupOnchain(t, chains, []string{"USDT-ignore"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7301)
	require.NoError(t, err)

	// Non-whitelisted token: ignored, no error, no booking.
	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xtxother", TxLogSeq: 0, Token: "0xrandomtoken",
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("1"), BlockNumber: 1,
	})
	require.NoError(t, err)
	assert.Nil(t, booking)

	// Unregistered `to` address: ignored, no error, no booking.
	unregistered, err := core.DeriveDepositAddress(itFactory, itInitHash, 7302)
	require.NoError(t, err)
	booking, err = h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xtxother2", TxLogSeq: 0, Token: "0xusdttoken",
		From: "0xsender", To: unregistered, Amount: decimal.RequireFromString("1"), BlockNumber: 1,
	})
	require.NoError(t, err)
	assert.Nil(t, booking)
}

// TestOnchain_RecheckPendingDeposits_HonorsRealBlockNumber is C1's
// regression: recheckPendingDeposits must compute confirmations from the
// booking's actually-stored BlockNumber against the chain's real current
// head, not silently treat every pending/confirming deposit as already past
// its confirmation threshold. Earlier tests all drive IngestDeposit/recheck
// with a fakeChainReader whose LatestBlock stub returned a constant 0,
// which never exercises this math at all -- that is exactly how both C1
// (BlockNumber never populated by either producer) and the recheck loop's
// blind spot went unnoticed. This test drives the real recheck loop
// (RunPendingRecheckOnce, not IngestDeposit's inline advanceConfirmation
// call) against a controllable chain head.
func TestOnchain_RecheckPendingDeposits_HonorsRealBlockNumber(t *testing.T) {
	const (
		chainID       = int64(1)
		token         = "0xusdttoken"
		confirmations = int32(6)
	)
	chains := chainSetWithToken(chainID, token, "USDT-recheck", confirmations)
	h := setupOnchain(t, chains, []string{"USDT-recheck"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7501)
	require.NoError(t, err)

	const txHash = "0xreallatest"
	h.reader.setIncluded(chainID, txHash, true) // tx is genuinely still on-chain throughout
	// ...and the log itself is there to be re-read: since money-out C-2 the
	// recheck loop corroborates the booking against the chain before
	// crediting it, so a fixture that only asserts inclusion is no longer
	// enough to get a deposit confirmed (that is the point of the fix).
	h.reader.setSightings(chainID, core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 0, BlockNumber: 100,
	})

	// First sighting: 0 confirmations at observation time, mined at block
	// 100 -- IngestDeposit's own advanceConfirmation call only ever sees this
	// single (stale) confirmations count, so it correctly stays "confirming"
	// (0 < 6). The bug this test targets is entirely in what happens AFTER,
	// on the recheck loop's own re-derivation.
	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 0, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("confirming"), booking.Status)

	// Chain head is only 2 blocks past the deposit's block -- 102-100+1 = 3
	// confirmations, still below the 6-confirmation threshold. Pre-fix, with
	// BlockNumber never persisted (always 0), this would have computed
	// 102-0+1 = 103 >= 6 and wrongly confirmed the deposit on this very
	// first recheck tick.
	h.reader.setLatestBlock(chainID, 102)
	require.NoError(t, h.svc.RunPendingRecheckOnce(ctx))

	stillPending, err := h.bookings.GetBooking(ctx, booking.UID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirming"), stillPending.Status, "must not confirm before the real confirmation threshold is met")
	assert.Empty(t, stillPending.JournalUID)

	// Chain head advances enough to cross the threshold -- 106-100+1 = 7 >= 6.
	h.reader.setLatestBlock(chainID, 106)
	require.NoError(t, h.svc.RunPendingRecheckOnce(ctx))

	confirmed, err := h.bookings.GetBooking(ctx, booking.UID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), confirmed.Status)
	assert.NotEmpty(t, confirmed.JournalUID)
}

// --- Sweep ---

func TestOnchain_Sweep_NonceReuseAndNoJournal(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-sweep", 2)
	h := setupOnchain(t, chains, []string{"USDT-sweep"})
	ctx := context.Background()

	da1, err := h.svc.EnsureDepositAddress(ctx, 7401)
	require.NoError(t, err)
	da2, err := h.svc.EnsureDepositAddress(ctx, 7402)
	require.NoError(t, err)

	h.scanner.balances[da1.Address] = decimal.NewFromInt(50) // above threshold
	h.scanner.balances[da2.Address] = decimal.NewFromInt(5)  // below threshold, excluded

	policy := core.SweepPolicy{
		ChainID:      chainID,
		Token:        token,
		MinThreshold: decimal.NewFromInt(10),
		GasCeiling:   decimal.NewFromInt(100),
		BatchLimit:   10,
		Interval:     time.Minute,
	}

	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))

	sweepUID := h.classificationUID(t, "sweep")
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{ClassificationUID: sweepUID, Status: "sent", Limit: 10})
	require.NoError(t, err)
	require.Len(t, bookings, 1)
	b := bookings[0]
	assert.True(t, decimal.NewFromInt(50).Equal(b.Amount))
	assert.Empty(t, b.JournalUID, "sweep bookings must never post a journal")
	assert.Equal(t, "0", b.Metadata["nonce"])
	assert.Equal(t, da1.Address, b.Metadata["addresses"])

	// BatchSweep must have been called with the resolved SweepTarget (address
	// + account holder), not a bare address -- CREATE2 derivation is one-way,
	// so the adapter cannot recover da1's holder from its address alone; the
	// registry lookup that supplies it must actually have happened.
	require.Len(t, h.sweeper.batchSweeps, 1)
	require.Len(t, h.sweeper.batchSweeps[0].targets, 1)
	assert.Equal(t, core.SweepTarget{Address: da1.Address, AccountHolder: 7401}, h.sweeper.batchSweeps[0].targets[0])

	// Second tick before inclusion: same in-flight booking is reused, no new
	// nonce and no new broadcast.
	h.reader.setIncluded(chainID, b.ChannelRef, false)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	assert.Equal(t, 1, h.sweeper.nextNonceCall, "nonce must be requested exactly once and reused thereafter")

	// Now the broadcast tx is included -- next tick confirms it.
	h.reader.setIncluded(chainID, b.ChannelRef, true)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))

	confirmed, err := h.bookings.GetBooking(ctx, b.UID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), confirmed.Status)
	assert.Empty(t, confirmed.JournalUID, "sweep bookings must never post a journal, even once confirmed")

	assert.Len(t, h.sweeper.batchSweeps, 1, "BatchSweep must be called exactly once across the whole flow (no gas-bump needed, tx included on first check)")
}

// TestOnchain_Sweep_FailedRevivesToSentWithNewNonce pins the M5 fix: a sweep
// booking that exhausts its gas-bump retries and terminates in "failed" must
// not stay stuck there forever. MaxSweepBumps(0) forces the very first stuck
// check to transition straight to "failed" (no bump attempts needed to
// reproduce the terminal state), then a subsequent sweep tick must revive
// the SAME booking (SweepLifecycle's failed->pending retry edge) with a
// freshly-requested nonce and drive it back to "sent" -- not silently no-op
// on the terminal booking, and not ErrConflict on a colliding idempotency
// key.
func TestOnchain_Sweep_FailedRevivesToSentWithNewNonce(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-revive", 2)
	h := setupOnchain(t, chains, []string{"USDT-revive"},
		service.WithMaxSweepBumps(0),
		service.WithSweepStuckAfter(0),
	)
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7601)
	require.NoError(t, err)
	h.scanner.balances[da.Address] = decimal.NewFromInt(50)

	policy := core.SweepPolicy{
		ChainID:      chainID,
		Token:        token,
		MinThreshold: decimal.NewFromInt(10),
		GasCeiling:   decimal.NewFromInt(100),
		BatchLimit:   10,
		Interval:     time.Minute,
	}

	// Tick 1: pending -> sent, nonce 0.
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	sweepUID := h.classificationUID(t, "sweep")
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{ClassificationUID: sweepUID, Status: "sent", Limit: 10})
	require.NoError(t, err)
	require.Len(t, bookings, 1)
	firstBookingUID := bookings[0].UID
	require.Equal(t, "0", bookings[0].Metadata["nonce"])

	// Tick 2: not included, maxSweepBumps=0 -> straight to terminal "failed".
	h.reader.setIncluded(chainID, bookings[0].ChannelRef, false)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	failedBooking, err := h.bookings.GetBooking(ctx, firstBookingUID)
	require.NoError(t, err)
	require.Equal(t, core.Status("failed"), failedBooking.Status)

	// Tick 3: must revive the SAME booking (not ErrConflict, not a silent
	// no-op) using a freshly-requested nonce, and re-broadcast.
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	revived, err := h.bookings.GetBooking(ctx, firstBookingUID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("sent"), revived.Status, "failed sweep must be revived to sent, not stuck or silently ignored")
	assert.Equal(t, firstBookingUID, revived.UID, "revival reuses the same booking (audit trail), not a new one")
	assert.Equal(t, "1", revived.Metadata["nonce"], "revival must use a freshly-requested nonce, not the stale/stuck one")

	require.Len(t, h.sweeper.batchSweeps, 2, "the revived attempt broadcasts a second batchSweep call")
	assert.Equal(t, uint64(0), h.sweeper.batchSweeps[0].nonce)
	assert.Equal(t, uint64(1), h.sweeper.batchSweeps[1].nonce, "revival's broadcast must carry the new nonce, not the stale one")

	// Tick 4: the revived broadcast gets included -> confirms cleanly.
	h.reader.setIncluded(chainID, revived.ChannelRef, true)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	confirmed, err := h.bookings.GetBooking(ctx, firstBookingUID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), confirmed.Status)
	assert.Empty(t, confirmed.JournalUID, "sweep bookings must never post a journal, even after a revival")
}

// TestOnchain_Sweep_TwoRevivalCycles_DoNotCollide pins W15-A's core hazard
// (docs/plans/2026-08-26-audit-remediation-contracts.md §7): Transition's
// idempotency key is now mandatory, and SweepLifecycle (unlike deposit's) has
// a real cycle -- failed -> pending -> sent -> failed -> pending -> ...
// (presets/sweep.go's failed->pending retry edge). A key derived from just
// (booking, to_status) -- e.g. "<uid>-failed" or "<uid>-pending" -- would be
// IDENTICAL across two distinct revival cycles: the second cycle's "failed"
// transition would find the FIRST cycle's booking_transition_receipts row,
// match on payload (plausible if ChannelRef/Amount happen to coincide), and
// silently return the first cycle's event without ever applying -- the
// booking would stay stuck wherever it already was instead of progressing.
//
// This test drives the SAME sweep booking through the failure+revival cycle
// TWICE and asserts the second cycle's "failed" and "pending" transitions
// actually apply: distinct events from the first cycle's, and real forward
// progress (nonce advances again, booking reaches "sent" and then
// "confirmed" a second time). onchain.go's sweepFailedKey/sweepReviveKey
// avoid the collision by folding in the cycle's own ChannelRef (the
// broadcast tx hash that opened it), which BatchSweep mints fresh every
// cycle -- see those helpers' doc comment.
func TestOnchain_Sweep_TwoRevivalCycles_DoNotCollide(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-revive2", 2)
	h := setupOnchain(t, chains, []string{"USDT-revive2"},
		service.WithMaxSweepBumps(0),
		service.WithSweepStuckAfter(0),
	)
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7701)
	require.NoError(t, err)
	h.scanner.balances[da.Address] = decimal.NewFromInt(50)

	policy := core.SweepPolicy{
		ChainID:      chainID,
		Token:        token,
		MinThreshold: decimal.NewFromInt(10),
		GasCeiling:   decimal.NewFromInt(100),
		BatchLimit:   10,
		Interval:     time.Minute,
	}

	// Cycle 1: pending -> sent (nonce 0) -> failed.
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	sweepUID := h.classificationUID(t, "sweep")
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{ClassificationUID: sweepUID, Status: "sent", Limit: 10})
	require.NoError(t, err)
	require.Len(t, bookings, 1)
	bookingUID := bookings[0].UID
	firstSentChannelRef := bookings[0].ChannelRef

	h.reader.setIncluded(chainID, firstSentChannelRef, false)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	afterCycle1Failed, err := h.bookings.GetBooking(ctx, bookingUID)
	require.NoError(t, err)
	require.Equal(t, core.Status("failed"), afterCycle1Failed.Status)
	require.Equal(t, firstSentChannelRef, afterCycle1Failed.ChannelRef, "failed keeps the cycle's own ChannelRef unchanged (recheckSweepSent's doc comment)")

	// Cycle 1's revival: failed -> pending -> sent (nonce 1).
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	afterCycle1Revived, err := h.bookings.GetBooking(ctx, bookingUID)
	require.NoError(t, err)
	require.Equal(t, core.Status("sent"), afterCycle1Revived.Status)
	secondSentChannelRef := afterCycle1Revived.ChannelRef
	require.NotEqual(t, firstSentChannelRef, secondSentChannelRef, "revival broadcasts a fresh tx, so ChannelRef must change across cycles")

	// Cycle 2: this second "sent" also fails to include -> failed again. This
	// is the exact case the naive "<uid>-failed" key would have collided on:
	// a SECOND, distinct application of Transition(..., ToStatus: "failed").
	h.reader.setIncluded(chainID, secondSentChannelRef, false)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	afterCycle2Failed, err := h.bookings.GetBooking(ctx, bookingUID)
	require.NoError(t, err)
	require.Equal(t, core.Status("failed"), afterCycle2Failed.Status,
		"the second cycle's failed transition must actually apply, not silently short-circuit to the first cycle's receipt")
	require.Equal(t, secondSentChannelRef, afterCycle2Failed.ChannelRef,
		"ChannelRef must reflect cycle 2's own broadcast, proving this failed transition really re-applied rather than replaying cycle 1's event")

	// Cycle 2's revival: failed -> pending -> sent (nonce 2). This is the
	// exact case the naive "<uid>-pending" key would have collided on: a
	// SECOND, distinct application of Transition(..., ToStatus: "pending").
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	afterCycle2Revived, err := h.bookings.GetBooking(ctx, bookingUID)
	require.NoError(t, err)
	require.Equal(t, core.Status("sent"), afterCycle2Revived.Status,
		"the second revival must actually apply, not silently short-circuit to the first revival's receipt")
	require.Equal(t, "2", afterCycle2Revived.Metadata["nonce"], "second revival must use a third, freshly-requested nonce")
	require.Len(t, h.sweeper.batchSweeps, 3, "three distinct broadcasts total: initial send, revival 1, revival 2")

	// Final tick: the second revival's broadcast gets included -> confirms.
	// This is the third distinct application of Transition(..., ToStatus:
	// "confirmed") across the whole flow -- pins sweepConfirmedKey the same way.
	h.reader.setIncluded(chainID, afterCycle2Revived.ChannelRef, true)
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))
	confirmed, err := h.bookings.GetBooking(ctx, bookingUID)
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), confirmed.Status)
	assert.Empty(t, confirmed.JournalUID, "sweep bookings must never post a journal, even after two revivals")
}

// TestOnchain_Sweep_UnreadableAddressDoesNotBlockReadableAddresses pins m-10
// (2026-08-26 independent review, third pass, `.local/independent-review-2026-08-26.md`):
// before this fix, ChainScanner.ScanBalances returned a single error the
// moment ANY address in the batch was unreadable, and sweepTick propagated
// that error straight out of the whole round -- one broken address meant
// zero addresses got swept that tick, no matter how many others were
// perfectly readable. This proves the "third path" the review asked for
// (neither treating unreadable as zero, nor aborting the whole round over
// it): da1 is unreadable, da2 is readable and above threshold -- the round
// must still sweep da2, and the unreadable address must be surfaced via
// core.Metrics.SweepAddressUnreadable, not silently dropped.
func TestOnchain_Sweep_UnreadableAddressDoesNotBlockReadableAddresses(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-unreadable", 2)
	h := setupOnchain(t, chains, []string{"USDT-unreadable"})
	ctx := context.Background()

	da1, err := h.svc.EnsureDepositAddress(ctx, 7601)
	require.NoError(t, err)
	da2, err := h.svc.EnsureDepositAddress(ctx, 7602)
	require.NoError(t, err)

	h.scanner.unreadable = map[string]bool{da1.Address: true}
	h.scanner.balances[da2.Address] = decimal.NewFromInt(50) // above threshold

	policy := core.SweepPolicy{
		ChainID:      chainID,
		Token:        token,
		MinThreshold: decimal.NewFromInt(10),
		GasCeiling:   decimal.NewFromInt(100),
		BatchLimit:   10,
		Interval:     time.Minute,
	}

	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))

	sweepUID := h.classificationUID(t, "sweep")
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{ClassificationUID: sweepUID, Status: "sent", Limit: 10})
	require.NoError(t, err)
	require.Len(t, bookings, 1, "da2's balance must still be swept even though da1 was unreadable this round")
	b := bookings[0]
	assert.True(t, decimal.NewFromInt(50).Equal(b.Amount))
	assert.Equal(t, da2.Address, b.Metadata["addresses"], "the unreadable address must not appear in the swept batch")

	h.metrics.mu.Lock()
	calls := h.metrics.sweepAddressUnreadable
	h.metrics.mu.Unlock()
	require.Len(t, calls, 1, "the unreadable address must be surfaced via the metric, not silently dropped")
	assert.Equal(t, sweepAddressUnreadableCall{chainID: chainID, count: 1}, calls[0])
}

func TestOnchain_Sweep_UnattributedToken(t *testing.T) {
	const chainID = int64(1)
	chains := core.ChainSet{
		chainID: {
			ChainID:       chainID,
			Confirmations: 2,
			Factory:       itFactory,
			InitHash:      itInitHash,
			CreditTokens:  map[string]core.TokenConfig{"0xusdttoken": {TokenAddress: "0xusdttoken", CurrencyCode: "USDT-unattr"}},
			SweepTokens: map[string]core.TokenConfig{
				core.SweepNativeToken: {TokenAddress: core.SweepNativeToken, CurrencyCode: "NATIVE-unattr"},
			},
		},
	}
	h := setupOnchain(t, chains, []string{"USDT-unattr", "NATIVE-unattr"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 7501)
	require.NoError(t, err)
	h.scanner.balances[da.Address] = decimal.NewFromInt(1)

	policy := core.SweepPolicy{
		ChainID:      chainID,
		Token:        core.SweepNativeToken,
		MinThreshold: decimal.Zero,
		GasCeiling:   decimal.NewFromInt(100),
		BatchLimit:   10,
		Interval:     time.Minute,
	}
	require.NoError(t, h.svc.RunSweepOnce(ctx, policy))

	sweepUID := h.classificationUID(t, "sweep")
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{ClassificationUID: sweepUID, Status: "sent", Limit: 10})
	require.NoError(t, err)
	require.Len(t, bookings, 1)
	assert.Equal(t, "native", bookings[0].Metadata["token"])
	assert.Empty(t, bookings[0].JournalUID)
}

// --- M3 compensating controls: threshold gate + reconciliation -> review
// (docs/plans/2026-07-11-crypto-deposit-sweep-design.md §9, I-21) ---

// TestOnchain_IngestDeposit_OverCeiling_RoutesToReview is the safety
// regression this whole control exists for (design doc §9.2): a single-source
// sighting whose amount exceeds AutoCreditCeiling must be parked in review,
// not auto-credited, even though it clears the confirmation threshold on its
// own -- this is exactly the unbounded-mint path M3 closes.
func TestOnchain_IngestDeposit_OverCeiling_RoutesToReview(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithCeilings(chainID, token, "USDT-overceil", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-overceil"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8001)
	require.NoError(t, err)

	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xoverceil", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("150"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("review"), booking.Status)
	assert.Empty(t, booking.JournalUID, "review must not post a journal (I-21)")
	assert.Equal(t, "over_ceiling", booking.Metadata["review_reason"])

	// Re-observing the same sighting while parked in review must be a no-op
	// (advanceConfirmation's "review" early-return), not re-evaluate the gate
	// or re-transition.
	replay, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xoverceil", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("150"),
		Confirmations: 6, BlockNumber: 100,
	})
	require.NoError(t, err)
	assert.Equal(t, core.Status("review"), replay.Status)
	assert.Empty(t, replay.JournalUID)
}

// TestOnchain_IngestDeposit_UnderCeiling_StillConfirms pins the opt-in
// contract: a deposit below AutoCreditCeiling takes the pre-M3 path
// unchanged (auto-credited with a journal as soon as it clears the
// confirmation threshold).
func TestOnchain_IngestDeposit_UnderCeiling_StillConfirms(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithCeilings(chainID, token, "USDT-underceil", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-underceil"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8002)
	require.NoError(t, err)

	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xunderceil", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("50"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("confirmed"), booking.Status)
	assert.NotEmpty(t, booking.JournalUID)
}

// TestOnchain_IngestDeposit_ReconcileMismatch_RoutesToReview drives the
// reconciliation gate in isolation (AutoCreditCeiling disabled): a second,
// independent source disagreeing with the primary sighting's amount routes
// to review even though the primary sighting alone would have confirmed.
func TestOnchain_IngestDeposit_ReconcileMismatch_RoutesToReview(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
		txHash  = "0xreconcilemismatch"
	)
	confirmer := newFakeDepositConfirmer()
	confirmer.set(chainID, txHash, 0, decimal.RequireFromString("999"), true) // disagrees with the primary sighting's amount

	chains := chainSetWithCeilings(chainID, token, "USDT-mismatch", 2, decimal.Zero, decimal.NewFromInt(10))
	h := setupOnchain(t, chains, []string{"USDT-mismatch"}, service.WithDepositConfirmer(confirmer))
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8003)
	require.NoError(t, err)

	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("review"), booking.Status)
	assert.Empty(t, booking.JournalUID)
	assert.Equal(t, "reconcile_mismatch", booking.Metadata["review_reason"])
	assert.Equal(t, 1, confirmer.calls)
}

// TestOnchain_IngestDeposit_ReconcileMatch_Confirms: the second source
// agreeing exactly (same amount, included=true) lets the deposit proceed to
// confirmed as normal.
func TestOnchain_IngestDeposit_ReconcileMatch_Confirms(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
		txHash  = "0xreconcilematch"
	)
	confirmer := newFakeDepositConfirmer()
	confirmer.set(chainID, txHash, 0, decimal.RequireFromString("100"), true)

	chains := chainSetWithCeilings(chainID, token, "USDT-match", 2, decimal.Zero, decimal.NewFromInt(10))
	h := setupOnchain(t, chains, []string{"USDT-match"}, service.WithDepositConfirmer(confirmer))
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8004)
	require.NoError(t, err)

	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("confirmed"), booking.Status)
	assert.NotEmpty(t, booking.JournalUID)
	assert.Equal(t, 1, confirmer.calls)
}

// TestOnchain_IngestDeposit_ReconcileBelowCeiling_SkipsRPCCall: amounts at or
// below ReconcileCeiling never call the second source at all (design doc
// §9.3: "小额不值得双查 RPC 成本").
func TestOnchain_IngestDeposit_ReconcileBelowCeiling_SkipsRPCCall(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	confirmer := newFakeDepositConfirmer() // no responses seeded -- any call would report included=false

	chains := chainSetWithCeilings(chainID, token, "USDT-belowreconcile", 2, decimal.Zero, decimal.NewFromInt(1000))
	h := setupOnchain(t, chains, []string{"USDT-belowreconcile"}, service.WithDepositConfirmer(confirmer))
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8005)
	require.NoError(t, err)

	booking, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xbelowreconcile", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("50"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.NotNil(t, booking)
	assert.Equal(t, core.Status("confirmed"), booking.Status)
	assert.NotEmpty(t, booking.JournalUID)
	assert.Zero(t, confirmer.calls, "amount at/below ReconcileCeiling must never call the second source")
}

// erroringDepositConfirmer implements service.DepositConfirmer by always
// returning err -- the mi4 regression fixture (a real second-source outage:
// RPC timeout, provider 5xx, etc.), as opposed to fakeDepositConfirmer's
// "no idea about this transfer" (included=false, no error) which models a
// second source that is reachable but disagrees.
type erroringDepositConfirmer struct{ err error }

func (c *erroringDepositConfirmer) ConfirmDeposit(ctx context.Context, chainID int64, txHash string, txLogSeq int32) (decimal.Decimal, bool, error) {
	return decimal.Zero, false, c.err
}

// TestOnchain_IngestDeposit_ReconcileError_FailsClosedStaysConfirming pins
// mi4 (docs/bugs/2026-07-11-m3-security-review.md): when the reconciliation
// gate's second source itself errors (as opposed to disagreeing), the
// deposit path must fail CLOSED -- IngestDeposit returns an error, the
// booking stays in "confirming" (neither auto-confirmed -- no unbounded
// mint on a source outage -- nor pushed into "review", which is reserved for
// a genuine disagreement a human needs to adjudicate), and no journal is
// ever posted. This is the safety-critical branch reviewGate/advanceConfirmation
// take when DepositConfirmer.ConfirmDeposit itself errors (onchain.go's
// reviewGate: "reconcile: %w" wrap), previously exercised only by
// inspection, never asserted.
func TestOnchain_IngestDeposit_ReconcileError_FailsClosedStaysConfirming(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
		txHash  = "0xreconcileerr"
	)
	confirmer := &erroringDepositConfirmer{err: fmt.Errorf("second source unreachable: timeout")}

	chains := chainSetWithCeilings(chainID, token, "USDT-reconcileerr", 2, decimal.Zero, decimal.NewFromInt(10))
	h := setupOnchain(t, chains, []string{"USDT-reconcileerr"}, service.WithDepositConfirmer(confirmer))
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8010)
	require.NoError(t, err)

	_, err = h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.Error(t, err, "a reconciliation-source error must fail closed, not be swallowed")

	depositUID := h.classificationUID(t, presets.DepositClassificationCode)
	bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{
		ClassificationUID: depositUID,
		Status:            "confirming",
		Limit:             100,
	})
	require.NoError(t, err)
	var found *core.Booking
	for i := range bookings {
		if bookings[i].ChannelRef == txHash+"#0" {
			found = &bookings[i]
		}
	}
	require.NotNil(t, found, "booking must exist and be parked in confirming, not lost")
	assert.Equal(t, core.Status("confirming"), found.Status, "must stay confirming -- neither auto-confirmed nor routed to review on a source ERROR (as opposed to a genuine disagreement)")
	assert.Empty(t, found.JournalUID, "no journal may be posted while fail-closed (I-21)")
}

// TestOnchain_IngestDeposit_ReconcileError_EscalatesToReviewAfterFailureLimit
// pins the mi5 fix (docs/bugs/2026-07-11-m3-security-review.md): a
// legitimate deposit must not be left silently stuck in "confirming"
// forever when the second source is persistently unavailable
// (working-agreements §3 -- "nothing happened" and "it's done" must be
// distinguishable). Below TokenConfig.ReconcileFailureLimit consecutive
// ConfirmDeposit errors, behavior is unchanged from mi4 (fail closed, stays
// confirming, error returned). On the failure that reaches the limit, the
// booking is escalated to "review" (review_reason=reconcile_unavailable)
// instead of being retried forever -- still no journal (I-21), but now a
// human can act on it instead of it rotting invisibly.
func TestOnchain_IngestDeposit_ReconcileError_EscalatesToReviewAfterFailureLimit(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
		txHash  = "0xreconcileescalate"
		limit   = int32(3)
	)
	confirmer := &erroringDepositConfirmer{err: fmt.Errorf("second source unreachable: timeout")}

	chains := chainSetWithReconcileFailureLimit(chainID, token, "USDT-reconcileescalate", 2, decimal.NewFromInt(10), limit)
	h := setupOnchain(t, chains, []string{"USDT-reconcileescalate"}, service.WithDepositConfirmer(confirmer))
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8011)
	require.NoError(t, err)

	sighting := core.DepositSighting{
		ChainID: chainID, TxHash: txHash, TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("100"),
		Confirmations: 5, BlockNumber: 100,
	}

	depositUID := h.classificationUID(t, presets.DepositClassificationCode)
	findBooking := func(t *testing.T) *core.Booking {
		t.Helper()
		bookings, _, err := h.bookings.ListBookings(ctx, core.BookingFilter{
			ClassificationUID: depositUID,
			Limit:             100,
		})
		require.NoError(t, err)
		for i := range bookings {
			if bookings[i].ChannelRef == txHash+"#0" {
				return &bookings[i]
			}
		}
		t.Fatal("booking not found")
		return nil
	}

	// Failures 1..limit-1: unchanged mi4 behavior -- fail closed, stays
	// confirming, no journal.
	for i := int32(1); i < limit; i++ {
		_, err := h.svc.IngestDeposit(ctx, sighting)
		require.Error(t, err, "failure %d/%d must still fail closed", i, limit)
		b := findBooking(t)
		assert.Equal(t, core.Status("confirming"), b.Status, "failure %d/%d must not yet escalate", i, limit)
		assert.Empty(t, b.JournalUID)
	}

	// Failure #limit: escalates to review instead of erroring -- the
	// second source has been down long enough that retrying forever is no
	// longer the right answer.
	_, err = h.svc.IngestDeposit(ctx, sighting)
	require.NoError(t, err, "the escalating call must not itself return an error -- it routes to review, a legitimate non-error outcome")
	b := findBooking(t)
	assert.Equal(t, core.Status("review"), b.Status, "must escalate to review once the consecutive-failure limit is reached")
	assert.Empty(t, b.JournalUID, "no journal may be posted while parked in review (I-21)")
	assert.Equal(t, "reconcile_unavailable", b.Metadata["review_reason"])
}

// --- M3.1 secure-by-default: Run() refuses to start with an unconfigured
// AutoCreditCeiling (design doc §9.2 addendum, MJ1) ---

// TestOnchain_Run_RejectsUnconfiguredAutoCreditCeiling pins MJ1: a
// CreditTokens entry that never set AutoCreditCeiling (chainSetWithToken's
// implicit zero value) must fail Run() outright, rather than silently
// running with the pre-M3 unbounded-mint trust model.
func TestOnchain_Run_RejectsUnconfiguredAutoCreditCeiling(t *testing.T) {
	chains := chainSetWithToken(1, "0xusdttoken", "USDT-run-reject", 2) // AutoCreditCeiling left at zero
	h := setupOnchain(t, chains, []string{"USDT-run-reject"})

	// Pre-cancel, exactly like the sibling *_Allows* tests below (F-m4,
	// test-credibility.md Minor). The gate under test runs at the very top
	// of Run, before any loop starts, so pre-cancelling cannot mask it --
	// but it changes what happens WHEN THE GATE REGRESSES: with
	// context.Background() the four background loops block forever, the
	// whole package hangs to -timeout, and 500 lines of goroutine dump take
	// every other test's result down with them. With a cancelled context the
	// same regression is one clean require.Error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.svc.Run(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, core.ErrInvalidInput)
	assert.Contains(t, err.Error(), "AutoCreditCeiling")
}

// TestOnchain_Run_AllowsExplicitUnboundedSentinel pins MJ1's escape hatch: a
// consumer that deliberately sets AutoCreditCeiling to
// core.UnboundedAutoCredit (an explicit risk acceptance) is NOT blocked by
// the same startup check.
func TestOnchain_Run_AllowsExplicitUnboundedSentinel(t *testing.T) {
	chains := chainSetWithCeilings(1, "0xusdttoken", "USDT-run-allow", 2, core.UnboundedAutoCredit, decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-run-allow"})

	// Pre-cancel: Run()'s background loops (watch/recheck/reorg-recheck) hit
	// their ctx.Done() case immediately, so Run() returns as soon as startup
	// validation passes -- this test only cares that validation didn't
	// reject the sentinel, not about the loops actually ticking.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.svc.Run(ctx)
	require.NoError(t, err)
}

// --- mi5: Run() refuses to start with an active reconciliation gate and no
// ReconcileFailureLimit (docs/bugs/2026-07-11-m3-security-review.md) ---

// TestOnchain_Run_RejectsUnconfiguredReconcileFailureLimit pins the mi5
// startup fence: a token with DepositConfirmer configured and
// ReconcileCeiling positive (the reconciliation gate genuinely active) but
// ReconcileFailureLimit left at zero must fail Run() outright, rather than
// silently retrying a persistent second-source outage forever.
func TestOnchain_Run_RejectsUnconfiguredReconcileFailureLimit(t *testing.T) {
	confirmer := &erroringDepositConfirmer{err: fmt.Errorf("unused")}
	chains := chainSetWithCeilings(1, "0xusdttoken", "USDT-run-reconcile-reject", 2, core.UnboundedAutoCredit, decimal.NewFromInt(10)) // ReconcileFailureLimit left at zero
	h := setupOnchain(t, chains, []string{"USDT-run-reconcile-reject"}, service.WithDepositConfirmer(confirmer))

	// Pre-cancelled for the same reason as its sibling above (F-m4).
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.svc.Run(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, core.ErrInvalidInput)
	assert.Contains(t, err.Error(), "ReconcileFailureLimit")
}

// TestOnchain_Run_AllowsReconcileGateDisabled pins mi5's opt-in scope: a
// consumer that never configures DepositConfirmer at all is unaffected by
// the ReconcileFailureLimit fence, regardless of ReconcileCeiling -- the
// whole reconciliation mechanism, and this fence with it, stays off by
// default (design doc §9.3).
func TestOnchain_Run_AllowsReconcileGateDisabled(t *testing.T) {
	chains := chainSetWithCeilings(1, "0xusdttoken", "USDT-run-reconcile-allow", 2, core.UnboundedAutoCredit, decimal.NewFromInt(10)) // ReconcileFailureLimit left at zero, no DepositConfirmer
	h := setupOnchain(t, chains, []string{"USDT-run-reconcile-allow"})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := h.svc.Run(ctx)
	require.NoError(t, err)
}

// TestOnchain_ApproveReview_PostsJournalWithEventLink pins the approve half
// of I-21: a reviewed booking has zero ledger effect until ApproveReview is
// called, at which point it posts the SAME deposit_confirm journal path
// (EventUID cross-link) the normal confirming->confirmed transition uses.
// Idempotent re-approval is a no-op, not a second journal.
func TestOnchain_ApproveReview_PostsJournalWithEventLink(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithCeilings(chainID, token, "USDT-approve", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-approve"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8006)
	require.NoError(t, err)

	reviewed, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xapprove", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("150"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("review"), reviewed.Status)
	require.Empty(t, reviewed.JournalUID)

	approved, err := h.svc.ApproveReview(ctx, reviewed.UID, "ops-alice")
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), approved.Status)
	assert.NotEmpty(t, approved.JournalUID)
	// MJ2: the approving actor must land on the booking's audit trail.
	assert.Equal(t, "ops-alice", approved.Metadata["approved_by"])

	journalUID := approved.JournalUID

	// The test's own name promises "PostsJournalWithEventLink" -- verify the
	// actual cross-link (events.journal_id -> journals.id), not just that
	// SOME journal exists. core.Booking has no EventUID field to assert this
	// through the Go API, so read the two tables directly the same way the
	// other pin tests in this package (e.g. authorize_pin_test.go) query
	// journals/events raw when the store interface doesn't expose what's
	// under test.
	var bookingID int64
	require.NoError(t, h.pool.QueryRow(ctx, "SELECT id FROM bookings WHERE uid=$1", approved.UID).Scan(&bookingID))

	var linkedJournalID int64
	require.NoError(t, h.pool.QueryRow(ctx,
		`SELECT COALESCE(journal_id, 0) FROM events
		 WHERE booking_id=$1 AND to_status='confirmed'
		 ORDER BY id DESC LIMIT 1`,
		bookingID,
	).Scan(&linkedJournalID))
	assert.NotZero(t, linkedJournalID, "the confirming event for this booking must carry a non-NULL journal_id (I-21 cross-link)")

	var journalUIDFromEvent string
	require.NoError(t, h.pool.QueryRow(ctx, "SELECT uid::text FROM journals WHERE id=$1", linkedJournalID).Scan(&journalUIDFromEvent))
	assert.Equal(t, journalUID, journalUIDFromEvent, "events.journal_id must resolve to the SAME journal ApproveReview returned as JournalUID")

	// Idempotent re-approval: no error, same booking, no second journal.
	again, err := h.svc.ApproveReview(ctx, reviewed.UID, "ops-alice")
	require.NoError(t, err)
	assert.Equal(t, core.Status("confirmed"), again.Status)
	assert.Equal(t, journalUID, again.JournalUID)
}

// TestOnchain_RejectReview_NoJournal pins the reject half of I-21: a rejected
// booking transitions to failed and NEVER posts a journal -- the deposit is
// never credited. Idempotent re-rejection is a no-op.
func TestOnchain_RejectReview_NoJournal(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithCeilings(chainID, token, "USDT-reject", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-reject"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8007)
	require.NoError(t, err)

	reviewed, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xreject", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("150"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("review"), reviewed.Status)

	rejected, err := h.svc.RejectReview(ctx, reviewed.UID, "ops-bob", "suspected fraud")
	require.NoError(t, err)
	assert.Equal(t, core.Status("failed"), rejected.Status)
	assert.Empty(t, rejected.JournalUID, "reject must never post a journal (I-21)")
	assert.Equal(t, "suspected fraud", rejected.Metadata["reject_reason"])
	// MJ2: the rejecting actor must land on the booking's audit trail.
	assert.Equal(t, "ops-bob", rejected.Metadata["rejected_by"])

	// Idempotent re-rejection: no error, same terminal booking, still no journal.
	again, err := h.svc.RejectReview(ctx, reviewed.UID, "ops-bob", "suspected fraud")
	require.NoError(t, err)
	assert.Equal(t, core.Status("failed"), again.Status)
	assert.Empty(t, again.JournalUID)
}

// TestOnchain_ApproveReview_RejectReview_ConflictWhenNotReview: calling
// either operation on a booking that never entered review is a conflict, not
// a silent no-op or a forced transition.
func TestOnchain_ApproveReview_RejectReview_ConflictWhenNotReview(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithToken(chainID, token, "USDT-notreview", 10) // high confirmation threshold -- stays "confirming"
	h := setupOnchain(t, chains, []string{"USDT-notreview"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8008)
	require.NoError(t, err)

	confirming, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xnotreview", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("50"),
		Confirmations: 0, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("confirming"), confirming.Status)

	_, err = h.svc.ApproveReview(ctx, confirming.UID, "ops-key")
	assert.ErrorIs(t, err, core.ErrConflict)

	_, err = h.svc.RejectReview(ctx, confirming.UID, "ops-key", "n/a")
	assert.ErrorIs(t, err, core.ErrConflict)
}

// TestOnchain_ApproveReview_RejectReview_RefuseNonDepositClassification pins
// mi1 (defense-in-depth, docs/bugs/2026-07-11-m3-security-review.md): even
// though today only the deposit classification's lifecycle ever reaches
// "review", ApproveReview/RejectReview must not trust a booking's status
// alone. A booking under a DIFFERENT classification that happens to reach a
// state also named "review" (simulating a hypothetical future preset, not
// today's installed bundle) must be refused, not silently driven through
// depositConfirmTemplate.
func TestOnchain_ApproveReview_RejectReview_RefuseNonDepositClassification(t *testing.T) {
	chains := chainSetWithCeilings(1, "0xusdttoken", "USDT-mi1", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-mi1"})
	ctx := context.Background()

	otherLifecycle := &core.Lifecycle{
		Initial:  "pending",
		Terminal: []core.Status{"done"},
		Transitions: map[core.Status][]core.Status{
			"pending": {"review"},
			"review":  {"done"},
		},
	}
	otherClass, err := h.classes.CreateClassification(ctx, core.ClassificationInput{
		Code:       "other-thing",
		Name:       "Other Thing",
		NormalSide: core.NormalSideCredit,
		IsSystem:   true,
		Lifecycle:  otherLifecycle,
	})
	require.NoError(t, err)

	currencies, err := h.currencies.ListCurrencies(ctx, false)
	require.NoError(t, err)
	var currencyUID string
	for _, c := range currencies {
		if c.Code == "USDT-mi1" {
			currencyUID = c.UID
		}
	}
	require.NotEmpty(t, currencyUID)

	otherBooking, err := h.bookings.CreateBooking(ctx, core.CreateBookingInput{
		ClassificationCode: otherClass.Code,
		AccountHolder:      9999,
		CurrencyUID:        currencyUID,
		Amount:             decimal.NewFromInt(1),
		IdempotencyKey:     "other-thing-1",
	})
	require.NoError(t, err)
	_, err = h.bookings.Transition(ctx, core.TransitionInput{
		BookingUID:     otherBooking.UID,
		ToStatus:       "review",
		Source:         "test",
		IdempotencyKey: "other-thing-1-review",
	})
	require.NoError(t, err)

	_, err = h.svc.ApproveReview(ctx, otherBooking.UID, "attacker")
	assert.ErrorIs(t, err, core.ErrConflict)

	_, err = h.svc.RejectReview(ctx, otherBooking.UID, "attacker", "n/a")
	assert.ErrorIs(t, err, core.ErrConflict)
}

// TestOnchain_ListReviews pins the HTTP review queue's backing query (design
// doc §9.4): only deposit bookings currently parked in review are returned --
// a booking that is confirming (never routed to review) or already resolved
// (approved back to confirmed) must not appear.
func TestOnchain_ListReviews(t *testing.T) {
	const (
		chainID = int64(1)
		token   = "0xusdttoken"
	)
	chains := chainSetWithCeilings(chainID, token, "USDT-listreviews", 2, decimal.NewFromInt(100), decimal.Zero)
	h := setupOnchain(t, chains, []string{"USDT-listreviews"})
	ctx := context.Background()

	da, err := h.svc.EnsureDepositAddress(ctx, 8009)
	require.NoError(t, err)

	// Stays in review.
	reviewed, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xlistreview1", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("150"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("review"), reviewed.Status)

	// Resolved out of review -- must not appear in the queue anymore.
	resolved, err := h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xlistreview2", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("200"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)
	require.Equal(t, core.Status("review"), resolved.Status)
	_, err = h.svc.ApproveReview(ctx, resolved.UID, "ops-key")
	require.NoError(t, err)

	// Never routed to review at all -- must not appear.
	_, err = h.svc.IngestDeposit(ctx, core.DepositSighting{
		ChainID: chainID, TxHash: "0xlistreview3", TxLogSeq: 0, Token: token,
		From: "0xsender", To: da.Address, Amount: decimal.RequireFromString("50"),
		Confirmations: 5, BlockNumber: 100,
	})
	require.NoError(t, err)

	bookings, next, err := h.svc.ListReviews(ctx, "", 50)
	require.NoError(t, err)
	assert.Empty(t, next)
	require.Len(t, bookings, 1)
	assert.Equal(t, reviewed.UID, bookings[0].UID)
	assert.Equal(t, core.Status("review"), bookings[0].Status)
	assert.Empty(t, bookings[0].JournalUID)
}
