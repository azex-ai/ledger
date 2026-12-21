package delivery

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/azex-ai/ledger/core"
)

// LocalDispatcher delivers events to in-process handlers by polling the same
// pending-events queue used by WebhookDeliverer.  It is intended for library
// mode where the caller registers callbacks via Worker.Subscribe() instead of
// configuring HTTP webhook endpoints.
//
// Claim-lease semantics: GetPendingEvents claims each event row for the
// duration of the lease by bumping next_attempt_at.  If the process crashes
// mid-batch the lease expires and the events become visible again.
//
// Error handling: if any handler returns an error the event is scheduled for
// retry (bounded by max_attempts, after which the store transitions it to
// 'dead') — the same at-least-once semantics as WebhookDeliverer. Handlers
// must therefore be idempotent per event UID. A permanently failing handler
// parks its events in 'dead' rather than stalling the queue forever.
//
// Safe for concurrent use: SetPoller and OnEvent may run while ProcessBatch
// is in flight. ProcessBatch reads the poller once, under mu, and uses that
// one value for the whole batch, so a batch is never claimed through one
// poller and marked delivered through another (2026-12-21 race audit F-2).
type LocalDispatcher struct {
	mu       sync.Mutex
	poller   EventPoller
	callback *CallbackDeliverer
	logger   core.Logger
	metrics  core.Metrics
}

// NewLocalDispatcher creates a LocalDispatcher backed by the given poller.
// Register handlers via the embedded CallbackDeliverer (exposed as Callback).
// metrics defaults to core.NopMetrics() when nil, matching NewWebhookDeliverer
// (I-N12: library-mode delivery had zero metrics coverage even though
// CAPACITY.md's event-delivery SLO is written against EventDelivered/
// EventDeliveryFailed/EventDead regardless of which deliverer emits them).
func NewLocalDispatcher(poller EventPoller, logger core.Logger, metrics core.Metrics) *LocalDispatcher {
	if metrics == nil {
		metrics = core.NopMetrics()
	}
	return &LocalDispatcher{
		poller:   poller,
		callback: NewCallbackDeliverer(),
		logger:   logger,
		metrics:  metrics,
	}
}

// SetPoller replaces the event poller. Safe to call concurrently with
// ProcessBatch: a batch already in flight finishes on the poller it started
// with, the next batch uses the new one. (service.Worker itself refuses
// SetLocalPoller once it is running; this guard is for direct users of
// LocalDispatcher.)
func (d *LocalDispatcher) SetPoller(poller EventPoller) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.poller = poller
}

// OnEvent registers an in-process callback. Safe to call concurrently with
// ProcessBatch (CallbackDeliverer is copy-on-write); a handler registered
// mid-batch first sees events from the next batch.
func (d *LocalDispatcher) OnEvent(fn func(context.Context, core.Event) error) {
	d.callback.OnEvent(fn)
}

// ProcessBatch polls up to batchSize pending events, invokes registered
// handlers, marks each fully-handled event delivered, and schedules failed
// ones for retry. Returns the number of events processed.
func (d *LocalDispatcher) ProcessBatch(ctx context.Context, batchSize int) (int, error) {
	d.mu.Lock()
	poller := d.poller
	d.mu.Unlock()
	if poller == nil {
		return 0, fmt.Errorf("delivery: local: event poller not configured")
	}
	events, err := poller.GetPendingEvents(ctx, batchSize)
	if err != nil {
		return 0, fmt.Errorf("delivery: local: poll: %w", err)
	}
	if len(events) == 0 {
		return 0, nil
	}

	for _, evt := range events {
		if invokeErr := d.callback.Deliver(ctx, evt.Event); invokeErr != nil {
			d.logger.Error("delivery: local: handler error, scheduling retry",
				"event_id", evt.InternalID,
				"attempts", evt.Attempts,
				"error", invokeErr,
			)
			// Mirror WebhookDeliverer.deliverEvent: the store decides dead vs
			// retry from the same threshold, EventDead is reported here purely
			// as an observability echo of that decision (I-N12).
			d.metrics.EventDeliveryFailed()
			if evt.MaxAttempts > 0 && evt.Attempts+1 >= evt.MaxAttempts {
				d.metrics.EventDead()
			}
			// Detached ctx: the handler already ran, so its outcome must be
			// recorded even if the parent was cancelled mid-batch. See
			// cleanupContext.
			markCtx, cancel := cleanupContext(ctx)
			retryErr := poller.MarkRetry(markCtx, evt.InternalID, evt.ClaimToken, time.Now().Add(retryDelay(evt.Attempts)))
			cancel()
			if retryErr != nil {
				d.logger.Error("delivery: local: mark retry failed",
					"event_id", evt.InternalID,
					"error", retryErr,
				)
			}
			continue
		}
		markCtx, cancel := cleanupContext(ctx)
		markErr := poller.MarkDelivered(markCtx, evt.InternalID, evt.ClaimToken)
		cancel()
		if markErr != nil {
			d.logger.Error("delivery: local: mark delivered failed",
				"event_id", evt.InternalID,
				"error", markErr,
			)
			continue
		}
		d.metrics.EventDelivered()
	}

	return len(events), nil
}
