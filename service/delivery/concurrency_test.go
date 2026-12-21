package delivery

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/core"
)

// endlessPoller hands back one event on every poll and records nothing, so
// every ProcessBatch call walks the whole handler list and both poller reads.
// Safe for concurrent use.
type endlessPoller struct{ polls atomic.Int64 }

func (p *endlessPoller) GetPendingEvents(context.Context, int) ([]PendingEvent, error) {
	p.polls.Add(1)
	return []PendingEvent{{InternalID: 1, Event: core.Event{UID: "evt-1"}}}, nil
}
func (*endlessPoller) MarkDelivered(context.Context, int64, time.Time) error        { return nil }
func (*endlessPoller) MarkRetry(context.Context, int64, time.Time, time.Time) error { return nil }
func (*endlessPoller) MarkDead(context.Context, int64, time.Time) error             { return nil }

// runConcurrently runs reader in a loop on its own goroutine while writer runs
// n times on the test goroutine, then stops the reader and waits for it. The
// writes only start once the reader is looping, and after each write the
// writer waits for the reader to complete another iteration -- so every
// write genuinely overlaps reads, instead of the writer finishing before the
// reader's goroutine is first scheduled.
func runConcurrently(t *testing.T, n int, reader func(), writer func(i int)) {
	t.Helper()
	stop := make(chan struct{})
	var iterations atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				reader()
				iterations.Add(1)
			}
		}
	}()
	for iterations.Load() == 0 {
		runtime.Gosched()
	}
	for i := range n {
		writer(i)
		next := iterations.Load() + 1
		for iterations.Load() < next {
			runtime.Gosched()
		}
	}
	close(stop)
	wg.Wait()
}

// TestCallbackDeliverer_OnEventDuringDeliver_NoRace pins 2026-12-21 race audit
// F-1 at the type that owned the bug: OnEvent appended to the slice Deliver
// was ranging over with no lock in common. Run under -race: before the fix
// the detector reported the append/range pair (and Deliver's read of the
// element being written); now OnEvent publishes a fresh slice under a mutex
// and Deliver ranges over the header it took under the same mutex.
func TestCallbackDeliverer_OnEventDuringDeliver_NoRace(t *testing.T) {
	d := NewCallbackDeliverer()
	var calls atomic.Int64
	handler := func(context.Context, core.Event) error { calls.Add(1); return nil }
	d.OnEvent(handler)
	var registered atomic.Int64
	registered.Store(1)

	ctx := context.Background()
	runConcurrently(t, 200,
		func() {
			if err := d.Deliver(ctx, core.Event{UID: "evt-1"}); err != nil {
				t.Error(err) // reader goroutine: Error, not require's FailNow
			}
		},
		func(int) {
			d.OnEvent(handler)
			registered.Add(1)
		},
	)

	// After registration has stopped, one Deliver must reach every handler
	// ever registered: the initial one plus one per writer call.
	calls.Store(0)
	require.NoError(t, d.Deliver(ctx, core.Event{UID: "evt-2"}))
	require.Equal(t, int64(registered.Load()), calls.Load())
}

// TestLocalDispatcher_SetPollerAndOnEventDuringProcessBatch_NoRace pins
// 2026-12-21 race audit F-2 at the dispatcher: SetPoller wrote d.poller while
// ProcessBatch read it (four times per batch) with no lock. ProcessBatch now
// reads it once under the same mutex SetPoller writes through.
func TestLocalDispatcher_SetPollerAndOnEventDuringProcessBatch_NoRace(t *testing.T) {
	first := &endlessPoller{}
	d := NewLocalDispatcher(first, core.NopLogger(), nil)
	d.OnEvent(func(context.Context, core.Event) error { return nil })

	ctx := context.Background()
	pollers := []*endlessPoller{{}, {}}
	runConcurrently(t, 200,
		func() {
			if _, err := d.ProcessBatch(ctx, 10); err != nil {
				t.Error(err) // reader goroutine: Error, not require's FailNow
			}
		},
		func(i int) {
			d.SetPoller(pollers[i%2])
			d.OnEvent(func(context.Context, core.Event) error { return nil })
		},
	)

	// The last SetPoller is the one the next batch uses.
	before := pollers[1].polls.Load()
	_, err := d.ProcessBatch(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, before+1, pollers[1].polls.Load())
}
