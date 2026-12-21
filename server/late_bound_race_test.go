package server_test

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/azex-ai/ledger/channel"
	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/server"
)

// countingMetricsHandler answers /metrics and counts how often it was reached.
type countingMetricsHandler struct{ hits atomic.Int64 }

func (h *countingMetricsHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.hits.Add(1)
	w.WriteHeader(http.StatusOK)
}

// syncNonceRecorder is a concurrency-safe in-memory WebhookNonceRecorder.
type syncNonceRecorder struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (r *syncNonceRecorder) TryRecordNonce(_ context.Context, nonce string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen[nonce] {
		return false, nil
	}
	r.seen[nonce] = true
	return true, nil
}

// TestServer_LateBoundSettersDuringRequests_NoRace pins 2026-12-21 race
// audit F-5: SetDepositAddressProvider, SetDepositIngester,
// SetDeadLetterService, SetDepositReviewer, SetWebhookNonceRecorder,
// SetMetricsHandler and SetHolderSurface each assigned a plain field that
// every request read with no lock, so calling one after the Server started
// serving -- which SetWebhookNonceRecorder's doc comment used to invite --
// raced every in-flight request. They are atomic now: run under -race, the
// setters below hammer the Server while requests read every one of those
// fields, and the detector must stay silent.
func TestServer_LateBoundSettersDuringRequests_NoRace(t *testing.T) {
	srv := newTestServerWith(func(o *testServerOpts) {
		o.channels = map[string]channel.Adapter{"legacy": fakeLegacyAdapter{bookingUID: "bk-1"}}
		o.booker = &recordingBooker{}
		o.bookingReader = &mockBookingReader{getFn: func(_ context.Context, uid string) (*core.Booking, error) {
			return &core.Booking{UID: uid, ClassificationUID: "cls-1", ChannelName: "legacy"}, nil
		}}
	})
	captureSlog(t) // keep the one-time "replay cache is NOT configured" warning out of the test output

	paths := []struct{ method, path string }{
		{http.MethodGet, "/metrics"},                          // metricsHandler
		{http.MethodGet, "/api/v1/deposits/dead-letters"},     // deadLetters
		{http.MethodGet, "/api/v1/deposits/reviews"},          // depositReviewer
		{http.MethodGet, "/api/v1/holders/1/deposit-address"}, // depositAddresses
		{http.MethodGet, "/api/v1/holder/balances"},           // holder
		{http.MethodPost, "/api/v1/webhooks/legacy"},          // webhookNonces
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var served atomic.Int64
	for _, p := range paths {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				var body any
				if p.method == http.MethodPost {
					body = map[string]any{"n": i}
				}
				doRequest(srv, p.method, p.path, body)
				served.Add(1)
			}
		}()
	}

	// Start writing only once requests are flowing, and after each round of
	// setter calls wait for at least one more request to complete: otherwise
	// the setter loop can finish before a reader goroutine is scheduled and
	// the test overlaps nothing.
	for served.Load() < int64(len(paths)) {
		runtime.Gosched()
	}
	metrics := &countingMetricsHandler{}
	nonces := &syncNonceRecorder{seen: map[string]bool{}}
	for i := range 200 {
		if i%2 == 0 {
			srv.SetMetricsHandler(metrics)
			srv.SetWebhookNonceRecorder(nonces)
			require.NoError(t, srv.SetHolderSurface(server.HolderConfig{TokenSecret: []byte(testHolderSecret)}, &stubHolderReader{}))
		} else {
			srv.SetMetricsHandler(nil)
			srv.SetWebhookNonceRecorder(nil)
		}
		srv.SetDepositAddressProvider(nil)
		srv.SetDepositIngester(nil)
		srv.SetDeadLetterService(nil)
		srv.SetDepositReviewer(nil)
		next := served.Load() + 1
		for served.Load() < next {
			runtime.Gosched()
		}
	}
	close(stop)
	wg.Wait()

	// The last write wins for the next request: metrics handler off after an
	// odd final iteration, then back on.
	srv.SetMetricsHandler(metrics)
	before := metrics.hits.Load()
	w := doRequest(srv, http.MethodGet, "/metrics", nil)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, before+1, metrics.hits.Load())
}
