package core

import (
	"context"
	"fmt"
	"time"

	"github.com/shopspring/decimal"
)

// PendingBalanceWriter implements the two-phase pending-balance pattern:
//
//	AddPending     → DR suspense (system)   CR pending (user)
//	ConfirmPending → DR pending (user)  + DR main_wallet (user)
//	                 CR suspense (system) + CR custodial (system)
//	CancelPending  → DR pending (user)      CR suspense (system)   (compensating)
//
// This interface is intentionally decoupled from Booker — callers without
// bookings (e.g. raw on-chain deposit pipelines) may use it directly.
type PendingBalanceWriter interface {
	// AddPending moves funds from the suspense (system) classification into the
	// pending (user) classification, signalling that a deposit is in-flight.
	AddPending(ctx context.Context, in AddPendingInput) (*Journal, error)

	// ConfirmPending settles a pending deposit: clears the pending classification
	// and credits the user's main wallet.  Must be called with the same
	// (AccountHolder, CurrencyUID) that was used in the matching AddPending call,
	// and should name that call's journal in PendingJournalUID (I-72).
	ConfirmPending(ctx context.Context, in ConfirmPendingInput) (*Journal, error)

	// CancelPending reverses a pending deposit by posting a compensating journal
	// (DR pending, CR suspense).  The original AddPending journal is never mutated.
	// Returns ErrInsufficientBalance if the pending classification balance is zero.
	CancelPending(ctx context.Context, in CancelPendingInput) (*Journal, error)
}

// PendingTimeoutSweeper expires pending deposits that have been sitting in the
// pending classification for longer than the supplied threshold.
//
// Implementations should process a bounded batch per call (e.g. 1 000 rows)
// and be safe to call concurrently. They must release only pending money
// older than the threshold — never a deposit still inside it — and must be
// able to sweep the same (holder, currency) again after an earlier expiry
// (I-72). The returned count is the releases the call posted.
//
// Pending deposits are tracked one by one (I-72): a confirm or cancel that
// names its deposit (ConfirmPendingInput.PendingJournalUID /
// CancelPendingInput.PendingJournalUID) settles that deposit, and a deposit
// older than the threshold is released for whatever is left of it, however
// many deposits after it were confirmed. A confirm or cancel that does not
// name its deposit is charged to the oldest pending deposits first; on a
// dimension that keeps receiving such unnamed confirmations an old deposit
// can then stay pending, and postgres.PendingStore reports those dimensions
// through Metrics.PendingExpiryBlocked.
type PendingTimeoutSweeper interface {
	ExpirePendingOlderThan(ctx context.Context, threshold time.Duration) (int, error)
}

// PendingExpiryBlocked is one (holder, currency) pending dimension the
// timeout sweeper cannot release although it held pending money older than
// the threshold (I-72, review-deposit R-2). Since 2026-12-22 this needs
// drains that do not name their deposit: those are charged to the oldest
// pending credit first, so an old deposit that never confirms can be charged
// with a newer deposit's unnamed confirmation and look settled.
//
// LEAST(Balance, HeldAtCutoff) bounds what may be stuck. RUNBOOK "Pending
// timeout sweeper" says how to find the deposit and release it by hand, and
// how to stop it recurring (name the deposit on confirm and cancel).
type PendingExpiryBlocked struct {
	AccountHolder int64           `json:"account_holder"`
	CurrencyUID   string          `json:"currency_uid"`
	Balance       decimal.Decimal `json:"balance"`
	HeldAtCutoff  decimal.Decimal `json:"held_at_cutoff"`
}

// AddPendingInput is the input to AddPending.
type AddPendingInput struct {
	// AccountHolder is the positive user ID.  The system counterpart (-AccountHolder)
	// is derived automatically.
	AccountHolder  int64             `json:"account_holder"`
	CurrencyUID    string            `json:"currency_uid"`
	Amount         decimal.Decimal   `json:"amount"`
	IdempotencyKey string            `json:"idempotency_key"`
	ActorID        int64             `json:"actor_id"`
	Source         string            `json:"source"`
	Metadata       map[string]string `json:"metadata"`
}

func (i AddPendingInput) Validate() error {
	if err := ValidateAmountMagnitude("add pending", "amount", i.Amount); err != nil {
		return err
	}
	if err := validateFreeformFields("pending: add", i.Source, i.Metadata); err != nil {
		return err
	}
	if i.AccountHolder == 0 {
		return fmt.Errorf("pending: add: account_holder required: %w", ErrInvalidInput)
	}
	if i.CurrencyUID == "" {
		return fmt.Errorf("pending: add: currency_uid required: %w", ErrInvalidInput)
	}
	if !i.Amount.IsPositive() {
		return fmt.Errorf("pending: add: amount must be positive: %w", ErrInvalidInput)
	}
	if i.IdempotencyKey == "" {
		return fmt.Errorf("pending: add: idempotency_key required: %w", ErrInvalidInput)
	}
	return nil
}

// ConfirmPendingInput is the input to ConfirmPending.
type ConfirmPendingInput struct {
	AccountHolder int64           `json:"account_holder"`
	CurrencyUID   string          `json:"currency_uid"`
	Amount        decimal.Decimal `json:"amount"`
	// PendingJournalUID names the deposit this call settles: the uid of
	// the deposit_pending journal AddPending returned. Optional; "" means
	// "not named" (the pre-2026-12-22 behaviour). See PendingJournalUIDKey.
	PendingJournalUID string            `json:"pending_journal_uid"`
	IdempotencyKey    string            `json:"idempotency_key"`
	ActorID           int64             `json:"actor_id"`
	Source            string            `json:"source"`
	Metadata          map[string]string `json:"metadata"`
}

func (i ConfirmPendingInput) Validate() error {
	if err := ValidateAmountMagnitude("confirm pending", "amount", i.Amount); err != nil {
		return err
	}
	if err := validateFreeformFields("pending: confirm", i.Source, i.Metadata); err != nil {
		return err
	}
	if i.AccountHolder == 0 {
		return fmt.Errorf("pending: confirm: account_holder required: %w", ErrInvalidInput)
	}
	if i.CurrencyUID == "" {
		return fmt.Errorf("pending: confirm: currency_uid required: %w", ErrInvalidInput)
	}
	if !i.Amount.IsPositive() {
		return fmt.Errorf("pending: confirm: amount must be positive: %w", ErrInvalidInput)
	}
	if i.IdempotencyKey == "" {
		return fmt.Errorf("pending: confirm: idempotency_key required: %w", ErrInvalidInput)
	}
	if _, ok := i.Metadata[PendingJournalUIDKey]; ok {
		return fmt.Errorf("pending: confirm: metadata key %q is reserved, set PendingJournalUID instead: %w", PendingJournalUIDKey, ErrInvalidInput)
	}
	return nil
}

// CancelPendingInput is the input to CancelPending.
type CancelPendingInput struct {
	AccountHolder int64           `json:"account_holder"`
	CurrencyUID   string          `json:"currency_uid"`
	Amount        decimal.Decimal `json:"amount"`
	// PendingJournalUID names the deposit this call settles: the uid of
	// the deposit_pending journal AddPending returned. Optional; "" means
	// "not named" (the pre-2026-12-22 behaviour). See PendingJournalUIDKey.
	PendingJournalUID string            `json:"pending_journal_uid"`
	Reason            string            `json:"reason"`
	IdempotencyKey    string            `json:"idempotency_key"`
	ActorID           int64             `json:"actor_id"`
	Source            string            `json:"source"`
	Metadata          map[string]string `json:"metadata"`
}

func (i CancelPendingInput) Validate() error {
	if err := ValidateAmountMagnitude("cancel pending", "amount", i.Amount); err != nil {
		return err
	}
	if err := validateFreeformFields("pending: cancel", i.Source, i.Metadata); err != nil {
		return err
	}
	if i.AccountHolder == 0 {
		return fmt.Errorf("pending: cancel: account_holder required: %w", ErrInvalidInput)
	}
	if i.CurrencyUID == "" {
		return fmt.Errorf("pending: cancel: currency_uid required: %w", ErrInvalidInput)
	}
	if !i.Amount.IsPositive() {
		return fmt.Errorf("pending: cancel: amount must be positive: %w", ErrInvalidInput)
	}
	if i.IdempotencyKey == "" {
		return fmt.Errorf("pending: cancel: idempotency_key required: %w", ErrInvalidInput)
	}
	if _, ok := i.Metadata[PendingJournalUIDKey]; ok {
		return fmt.Errorf("pending: cancel: metadata key %q is reserved, set PendingJournalUID instead: %w", PendingJournalUIDKey, ErrInvalidInput)
	}
	return nil
}

// PendingJournalUIDKey is the journal metadata key under which
// ConfirmPending / CancelPending record ConfirmPendingInput.PendingJournalUID
// / CancelPendingInput.PendingJournalUID, and under which the timeout
// sweeper names the deposit each release expires. Reserved: callers set it
// through the input field, never through Metadata.
const PendingJournalUIDKey = "pending_journal_uid"
