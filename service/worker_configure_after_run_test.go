package service

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/service/delivery"
)

// countingPoller hands back one event on every poll, so every event_callback
// tick walks the handler list and reads the poller. Safe for concurrent use.
type countingPoller struct{ polls atomic.Int64 }

func (p *countingPoller) GetPendingEvents(context.Context, int) ([]delivery.PendingEvent, error) {
	p.polls.Add(1)
	return []delivery.PendingEvent{{InternalID: 1, Event: core.Event{UID: "evt-1"}}}, nil
}
func (*countingPoller) MarkDelivered(context.Context, int64, time.Time) error        { return nil }
func (*countingPoller) MarkRetry(context.Context, int64, time.Time, time.Time) error { return nil }
func (*countingPoller) MarkDead(context.Context, int64, time.Time) error             { return nil }

// countingBatchProcessor stands in for the webhook EventBatchProcessor.
type countingBatchProcessor struct{ calls atomic.Int64 }

func (p *countingBatchProcessor) ProcessBatch(context.Context, int) (int, error) {
	p.calls.Add(1)
	return 0, nil
}

// startWorker runs w on a background goroutine and returns a stop function
// that cancels it and asserts Run returned nil.
func startWorker(t *testing.T, w *Worker) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	return func() {
		cancel()
		require.NoError(t, <-done)
	}
}

// TestWorker_SubscribeAfterRun_RejectedEvenWithExistingSubscriber pins
// 2026-12-21 race audit F-1 (reproduced with the race detector): only the
// FIRST Subscribe after Run used to be refused. With a subscriber already
// registered, a later Subscribe returned nil and appended to the handler list
// the running event_callback loop was ranging over -- no lock in common, so
// -race flagged it, and the new handler could miss events that were then
// marked delivered. Every Subscribe after Run is now refused, and the
// handlers it was handed never run.
func TestWorker_SubscribeAfterRun_RejectedEvenWithExistingSubscriber(t *testing.T) {
	w := newMinimalWorker(core.NewEngine())
	poller := &countingPoller{}
	require.NoError(t, w.SetLocalPoller(poller))
	require.NoError(t, w.Subscribe(func(context.Context, core.Event) error { return nil }))
	w.config.EventDeliveryInterval = time.Millisecond

	stop := startWorker(t, w)
	require.Eventually(t, func() bool { return poller.polls.Load() >= 2 }, 5*time.Second, time.Millisecond,
		"the event_callback loop must be ticking before the late Subscribe calls start")

	var lateCalls atomic.Int64
	late := func(context.Context, core.Event) error { lateCalls.Add(1); return nil }
	for range 50 {
		require.ErrorIs(t, w.Subscribe(late), core.ErrInvalidInput)
		time.Sleep(time.Millisecond)
	}
	polled := poller.polls.Load()
	require.Eventually(t, func() bool { return poller.polls.Load() > polled+2 }, 5*time.Second, time.Millisecond)
	stop()

	assert.Zero(t, lateCalls.Load(), "a refused Subscribe must not have registered its handler")
}

// TestWorker_SetLocalPollerAfterRun_Rejected pins 2026-12-21 race audit F-2
// (reproduced with the race detector): SetLocalPoller after Run rewrote the
// dispatcher's poller while the event_callback loop was reading it. It is now
// refused, and the running loop keeps the poller it started with.
func TestWorker_SetLocalPollerAfterRun_Rejected(t *testing.T) {
	w := newMinimalWorker(core.NewEngine())
	poller := &countingPoller{}
	require.NoError(t, w.SetLocalPoller(poller))
	require.NoError(t, w.Subscribe(func(context.Context, core.Event) error { return nil }))
	w.config.EventDeliveryInterval = time.Millisecond

	stop := startWorker(t, w)
	require.Eventually(t, func() bool { return poller.polls.Load() >= 2 }, 5*time.Second, time.Millisecond)

	replacement := &countingPoller{}
	for range 50 {
		require.ErrorIs(t, w.SetLocalPoller(replacement), core.ErrInvalidInput)
		time.Sleep(time.Millisecond)
	}
	polled := poller.polls.Load()
	require.Eventually(t, func() bool { return poller.polls.Load() > polled+2 }, 5*time.Second, time.Millisecond,
		"the original poller must keep being used")
	stop()

	assert.Zero(t, replacement.polls.Load(), "a refused SetLocalPoller must not have swapped the poller in")
}

// TestWorker_SettersAfterRun_Rejected pins 2026-12-21 race audit F-3: every
// Set* method and AllowSilent wrote a plain field with no lock, while Run's
// job closures re-read eventDeliverer / fullReconcile / partition /
// attestation on every tick, so a setter called on a running Worker was a
// data race (and SetEventDeliverer(nil) turned every later tick into a
// recovered nil-interface panic). Run now snapshots the configuration under
// the lock every setter takes, and every setter refuses once Run started --
// changing nothing.
func TestWorker_SettersAfterRun_Rejected(t *testing.T) {
	w := newMinimalWorker(core.NewEngine())
	deliverer := &countingBatchProcessor{}
	require.NoError(t, w.SetEventDeliverer(deliverer))
	w.config.EventDeliveryInterval = time.Millisecond

	stop := startWorker(t, w)
	require.Eventually(t, func() bool { return deliverer.calls.Load() >= 2 }, 5*time.Second, time.Millisecond)

	for range 20 {
		require.ErrorIs(t, w.SetEventDeliverer(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetFullReconciler(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetPartitionService(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetAttestor(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetPool(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetAuthVerifier(nil), core.ErrInvalidInput)
		require.ErrorIs(t, w.SetRuntimeRoleWarning(errors.New("late")), core.ErrInvalidInput)
		require.ErrorIs(t, w.AllowSilent(), core.ErrInvalidInput)
		_ = w.StartupReport() // concurrent reader of the same fields
		time.Sleep(time.Millisecond)
	}

	called := deliverer.calls.Load()
	require.Eventually(t, func() bool { return deliverer.calls.Load() > called+2 }, 5*time.Second, time.Millisecond,
		"the deliverer captured at Run must keep running: SetEventDeliverer(nil) was refused")
	stop()

	r := w.StartupReport()
	assert.True(t, r.EventDeliveryWebhook, "refused setters must not have changed the configuration")
	assert.Empty(t, r.RuntimeRoleWarning)
}
