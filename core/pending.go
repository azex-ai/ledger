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
	// (AccountHolder, CurrencyUID) that was used in the matching AddPending call.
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
// The guarantee is one-sided. Because ConfirmPending / CancelPending name an
// amount and not a deposit, an implementation that never releases fresh
// money cannot always tell an old deposit that is stuck from one that was
// settled: postgres.PendingStore misses a never-confirmed deposit on a
// dimension that keeps receiving confirmed deposits, and reports such
// dimensions through Metrics.PendingExpiryBlocked instead (I-72).
type PendingTimeoutSweeper interface {
	ExpirePendingOlderThan(ctx context.Context, threshold time.Duration) (int, error)
}

// PendingExpiryBlocked is one (holder, currency) pending dimension the
// timeout sweeper cannot release although it held pending money older than
// the threshold (I-72's liveness limit, review-deposit R-2): the money the
// dimension held at the cutoff is still partly there, but every drain since
// is charged to the oldest credit first, so nothing counts as stale.
//
// LEAST(Balance, HeldAtCutoff) bounds what may be stuck. Pending is fungible,
// so the ledger cannot say which deposit it is; RUNBOOK "Pending timeout
// sweeper" says how to find out and release it by hand.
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
	AccountHolder  int64             `json:"account_holder"`
	CurrencyUID    string            `json:"currency_uid"`
	Amount         decimal.Decimal   `json:"amount"`
	IdempotencyKey string            `json:"idempotency_key"`
	ActorID        int64             `json:"actor_id"`
	Source         string            `json:"source"`
	Metadata       map[string]string `json:"metadata"`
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
	return nil
}

// CancelPendingInput is the input to CancelPending.
type CancelPendingInput struct {
	AccountHolder  int64             `json:"account_holder"`
	CurrencyUID    string            `json:"currency_uid"`
	Amount         decimal.Decimal   `json:"amount"`
	Reason         string            `json:"reason"`
	IdempotencyKey string            `json:"idempotency_key"`
	ActorID        int64             `json:"actor_id"`
	Source         string            `json:"source"`
	Metadata       map[string]string `json:"metadata"`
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
	return nil
}
