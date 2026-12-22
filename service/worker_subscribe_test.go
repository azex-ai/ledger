package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/internal/testwait"
	"github.com/azex-ai/ledger/service/delivery"
)

// ---------------------------------------------------------------------------
// Fake EventPoller for in-process subscription tests
// ---------------------------------------------------------------------------

// fakeEventPoller hands out a fixed batch of events once, then returns empty.
type fakeEventPoller struct {
	mu        sync.Mutex // the worker writes while testwait.RunUntil reads
	events    []delivery.PendingEvent
	delivered []int64
	retried   []int64
}

func (f *fakeEventPoller) GetPendingEvents(_ context.Context, limit int) ([]delivery.PendingEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) == 0 {
		return nil, nil
	}
	n := limit
	if n > len(f.events) {
		n = len(f.events)
	}
	batch := f.events[:n]
	f.events = f.events[n:]
	return batch, nil
}

func (f *fakeEventPoller) MarkDelivered(_ context.Context, id int64, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, id)
	return nil
}

func (f *fakeEventPoller) MarkRetry(_ context.Context, id int64, _ time.Time, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retried = append(f.retried, id)
	return nil
}
func (f *fakeEventPoller) MarkDead(_ context.Context, _ int64, _ time.Time) error { return nil }

// settled reports whether n events have been marked delivered or retried.
func (f *fakeEventPoller) settled(n int) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.delivered)+len(f.retried) >= n
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestWorker_Subscribe_HandlerReceivesEvent verifies that a handler registered
// via Worker.Subscribe is invoked when the worker's event_callback loop fires.
func TestWorker_Subscribe_HandlerReceivesEvent(t *testing.T) {
	engine := core.NewEngine()

	poller := &fakeEventPoller{
		events: []delivery.PendingEvent{
			{InternalID: 1, Event: core.Event{UID: "evt-1", ClassificationCode: "deposit", BookingUID: "bk-10", ToStatus: "confirmed"}},
		},
	}

	// Build a minimal worker.
	worker := newMinimalWorker(engine)
	require.NoError(t, worker.SetLocalPoller(poller))
	var receivedUID atomic.Value
	require.NoError(t, worker.Subscribe(func(_ context.Context, e core.Event) error {
		receivedUID.Store(e.UID)
		return nil
	}))

	// Give event_callback one tick — use a very short interval.
	worker.config.EventDeliveryInterval = 5 * time.Millisecond

	require.NoError(t, testwait.RunUntil(t, worker.Run, poller.settled(1)))

	// Handler must have been invoked with event evt-1.
	assert.Equal(t, "evt-1", receivedUID.Load(), "expected handler to receive event evt-1")
	// Event must have been marked delivered.
	assert.Equal(t, []int64{1}, poller.delivered)
}

// TestWorker_Subscribe_HandlerErrorDoesNotBlockQueue verifies that a failing
// handler does not block the queue: the failed event is scheduled for retry
// (at-least-once, mirroring webhook delivery) while subsequent events are
// still processed and delivered.
func TestWorker_Subscribe_HandlerErrorDoesNotBlockQueue(t *testing.T) {
	engine := core.NewEngine()

	poller := &fakeEventPoller{
		events: []delivery.PendingEvent{
			{InternalID: 1, Event: core.Event{UID: "evt-1", ClassificationCode: "deposit", BookingUID: "bk-10", ToStatus: "confirmed"}},
			{InternalID: 2, Event: core.Event{UID: "evt-2", ClassificationCode: "deposit", BookingUID: "bk-11", ToStatus: "confirmed"}},
		},
	}

	var processedCount atomic.Int64

	worker := newMinimalWorker(engine)
	require.NoError(t, worker.SetLocalPoller(poller))
	require.NoError(t, worker.Subscribe(func(_ context.Context, e core.Event) error {
		processedCount.Add(1)
		if e.UID == "evt-1" {
			return assert.AnError // handler fails for event 1
		}
		return nil
	}))
	worker.config.EventDeliveryInterval = 5 * time.Millisecond

	require.NoError(t, testwait.RunUntil(t, worker.Run, poller.settled(2)))

	// Both events should have been processed despite the error on event 1;
	// event 1 goes to retry (not delivered), event 2 is delivered.
	assert.GreaterOrEqual(t, processedCount.Load(), int64(2))
	assert.Contains(t, poller.delivered, int64(2))
	assert.NotContains(t, poller.delivered, int64(1), "a failed handler's event must be retried, not marked delivered")
	assert.Contains(t, poller.retried, int64(1), "the failed event must be scheduled for retry")
}

// TestLocalDispatcher_ProcessBatch_NilPollerError verifies that ProcessBatch
// returns an error when no poller has been configured.
func TestLocalDispatcher_ProcessBatch_NilPollerError(t *testing.T) {
	d := delivery.NewLocalDispatcher(nil, core.NewEngine().Logger(), core.NewEngine().Metrics())
	_, err := d.ProcessBatch(context.Background(), 10)
	require.Error(t, err, "expected error when poller is nil")
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// newMinimalWorker builds a Worker backed by stub services suitable for
// testing only the event_callback path.
func newMinimalWorker(engine *core.Engine) *Worker {
	rollupSvc := NewRollupService(
		&mockRollupQueuer{},
		newMockCheckpointRW(),
		&mockEntrySummer{},
		&mockClassificationLister{},
		engine,
	)
	expirationSvc := NewExpirationService(
		&mockExpiredReservationFinder{},
		&mockReservationReleaser{},
		nil, nil, nil,
		engine,
	)
	reconcileSvc := NewReconciliationService(
		&mockGlobalSummer{},
		&mockAccountEntrySummer{},
		&mockCheckpointReader{},
		&mockClassificationLister{},
		engine,
	)
	snapshotSvc := NewSnapshotService(
		&mockHistoricalBalanceLister{},
		&mockSnapshotWriter{},
		engine,
	)
	systemRollupSvc := NewSystemRollupService(
		&mockCheckpointAggregator{},
		&mockSystemRollupWriter{},
		engine,
	)

	config := WorkerConfig{
		RollupInterval:         time.Hour, // won't fire
		RollupBatchSize:        10,
		ExpirationInterval:     time.Hour,
		ExpirationBatchSize:    10,
		ReconcileInterval:      time.Hour,
		SnapshotInterval:       time.Hour,
		SystemRollupInterval:   time.Hour,
		EventDeliveryInterval:  time.Hour, // webhook path disabled
		EventDeliveryBatchSize: 10,
	}

	w := NewWorker(rollupSvc, expirationSvc, reconcileSvc, snapshotSvc, systemRollupSvc, config, engine)
	// AllowSilent: this test builds a Worker with core.NewEngine's default
	// (no-op) logger and asserts on behaviour rather than log lines, so the
	// silence is deliberate -- Worker.Run otherwise refuses to start under it.
	if err := w.AllowSilent(); err != nil {
		panic(err) // a freshly built, never-run Worker cannot refuse
	}
	return w
}

// TestWorker_PollerWithoutSubscribe_DoesNotDrainQueue pins the reason
// SetLocalPoller does not create the dispatcher.
//
// LocalDispatcher marks every event it polls as delivered, and with no
// handlers registered delivery trivially "succeeds" -- so a callback loop
// running on a worker nobody subscribed to would consume the queue that
// webhook delivery reads from and mark it done, with no handler having seen
// anything. ledger.Service.Worker wires a poller into every worker it builds,
// so that combination is now the default rather than an unusual one.
func TestWorker_PollerWithoutSubscribe_DoesNotDrainQueue(t *testing.T) {
	engine := core.NewEngine()

	poller := &fakeEventPoller{
		events: []delivery.PendingEvent{
			{InternalID: 1, Event: core.Event{UID: "evt-1", ClassificationCode: "deposit", BookingUID: "bk-10", ToStatus: "confirmed"}},
		},
	}

	worker := newMinimalWorker(engine)
	require.NoError(t, worker.SetLocalPoller(poller))
	// Deliberately no Subscribe call.
	worker.config.EventDeliveryInterval = 5 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	require.NoError(t, worker.Run(ctx))

	assert.Empty(t, poller.delivered,
		"a worker with no subscribers must not mark events delivered -- those events still belong to whoever does read the queue")
	assert.Empty(t, poller.retried, "and must not touch them at all")
}

// TestWorker_SubscribeAfterPoller_UsesTheStoredPoller pins that the poller
// survives being set before the dispatcher exists. SetLocalPoller no longer
// creates the dispatcher, so the poller has to be held somewhere until
// Subscribe builds one -- and if it were not, Subscribe would build a
// dispatcher with a nil poller that fails on every tick and delivers nothing,
// which is exactly the bug this ordering used to have.
func TestWorker_SubscribeAfterPoller_UsesTheStoredPoller(t *testing.T) {
	engine := core.NewEngine()

	poller := &fakeEventPoller{
		events: []delivery.PendingEvent{
			{InternalID: 7, Event: core.Event{UID: "evt-7", ClassificationCode: "deposit", BookingUID: "bk-70", ToStatus: "confirmed"}},
		},
	}

	worker := newMinimalWorker(engine)
	require.NoError(t, worker.SetLocalPoller(poller)) // poller first...
	var got atomic.Value
	require.NoError(t, worker.Subscribe(func(_ context.Context, e core.Event) error { // ...dispatcher second
		got.Store(e.UID)
		return nil
	}))
	worker.config.EventDeliveryInterval = 5 * time.Millisecond

	require.NoError(t, testwait.RunUntil(t, worker.Run, poller.settled(1)))

	assert.Equal(t, "evt-7", got.Load(), "the handler must receive the event the pre-set poller returns")
	assert.Equal(t, []int64{7}, poller.delivered)
}
