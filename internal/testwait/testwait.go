// Package testwait holds waits for tests that must not depend on how fast the
// machine is. A condition ends the wait; the only duration here is Guard, and
// it is reached only by a test that is already broken.
package testwait

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// Guard bounds a wait that would otherwise hang the test binary.
const Guard = time.Minute

const poll = 2 * time.Millisecond

// RunUntil runs run until done reports true, then cancels its context and
// returns its error. It fails the test if run returns before done does.
//
// It replaces "run the loop for 100 ms, then expect at least one tick": on a
// busy machine 100 ms can pass before the first tick. done is called while
// run is still running, so it must be safe for concurrent use.
func RunUntil(t testing.TB, run func(context.Context) error, done func() bool) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- run(ctx) }()

	guard := time.NewTimer(Guard)
	defer guard.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		select {
		case err := <-result:
			if !done() {
				t.Fatalf("run returned before the awaited condition held: %v", err)
			}
			return err
		case <-guard.C:
			cancel()
			t.Fatalf("the awaited condition did not hold within %v; run returned: %v", Guard, <-result)
		case <-tick.C:
			if done() {
				cancel()
				return <-result
			}
		}
	}
}

// Cheaply runs fn and fails the test if the process allocates more than limit
// bytes before it returns. For code that must refuse an input without
// expanding it: the expansion shows as memory however fast or slow the
// machine is, where a time budget also fails on a scheduling delay.
//
// The count is process-wide, so do not call it from a parallel test.
func Cheaply(t testing.TB, limit uint64, fn func() error) error {
	t.Helper()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	before := stats.TotalAlloc
	check := func() {
		t.Helper()
		runtime.ReadMemStats(&stats)
		if got := stats.TotalAlloc - before; got > limit {
			t.Fatalf("allocated %d bytes, want at most %d: the input was expanded", got, limit)
		}
	}

	result := make(chan error, 1)
	go func() { result <- fn() }()
	guard := time.NewTimer(Guard)
	defer guard.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		select {
		case err := <-result:
			check()
			return err
		case <-tick.C:
			check()
		case <-guard.C:
			t.Fatalf("did not return within %v", Guard)
		}
	}
}
