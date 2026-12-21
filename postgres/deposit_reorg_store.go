package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

// DepositReorgStore persists deposit chain anomalies -- a confirmed
// deposit whose transaction left the canonical chain (deep reorg), and a
// failed deposit whose transaction came back (see core.DepositReorg for why
// a log line and a counter were not enough). Implements
// service.ReorgRecorder.
type DepositReorgStore struct {
	pool *pgxpool.Pool
	db   DBTX
	q    *sqlcgen.Queries
}

// NewDepositReorgStore creates a DepositReorgStore backed by a connection pool.
func NewDepositReorgStore(pool *pgxpool.Pool) *DepositReorgStore {
	return &DepositReorgStore{pool: pool, db: pool, q: sqlcgen.New(pool)}
}

// WithDB returns a clone of the DepositReorgStore bound to an existing transaction.
func (s *DepositReorgStore) WithDB(db DBTX) *DepositReorgStore {
	return &DepositReorgStore{pool: nil, db: db, q: sqlcgen.New(db)}
}

// RecordReorg records one detection of an anomaly for (bookingUID, kind).
//
// With an open row, it only advances that row's last_seen_at (strictly):
// re-detecting the same anomaly on every recheck tick must not append a new
// row, but must still record that it is STILL observable.
//
// With no open row it opens one -- also when an operator already resolved an
// earlier episode (F5, 2026-12-21 race audit). A resolved row is invisible to
// HasOpenReorg and ListOpenReorgs, so the old "bump the resolved row" left a
// tx that left the chain again after a false-alarm close-out, or an anomaly
// observed while the operator was resolving it, with no open record at all;
// once the booking was outside the recheck window nothing looked again
// (I-63). The resolved episode and its note are left untouched as history.
//
// The one detection that does NOT reopen: a deep reorg whose credited
// journal (journalUID) is fully reversed, after an earlier episode was
// resolved. That is RUNBOOK §12 done -- the tx stays off chain, and the
// recheck keeps reporting it until the booking leaves its window; reopening
// then would make a close-out impossible to keep. A partial reversal does
// not count: the rest of the credit still stands on a tx that is not there.
func (s *DepositReorgStore) RecordReorg(ctx context.Context, kind, bookingUID string, chainID int64, txHash, journalUID string) error {
	if kind != core.ReorgKindDeepReorg && kind != core.ReorgKindShallowReorgFailed {
		return fmt.Errorf("postgres: record reorg: unknown kind %q: %w", kind, core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	handled, err := s.anomalyHandledInLedger(ctx, kind, journalUID)
	if err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	if _, err := s.q.RecordDepositReorg(ctx, sqlcgen.RecordDepositReorgParams{
		Uid:        newUID(),
		Kind:       kind,
		BookingUid: bookingID,
		ChainID:    chainID,
		TxHash:     txHash,
		JournalUid: journalUID,
		Handled:    handled,
	}); err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	return nil
}

// anomalyHandledInLedger reports whether the ledger's own records show the
// anomaly kind was dealt with: for a deep reorg, the credited journal fully
// reversed. A shallow_reorg_failed anomaly (a failed deposit whose tx came
// back) is remedied by a manual credit the ledger cannot tie to the booking,
// so it is never "handled" from here -- and its re-detection after a
// close-out only happens in the narrow race with the resolve itself, where
// reopening is the safe side.
func (s *DepositReorgStore) anomalyHandledInLedger(ctx context.Context, kind, journalUID string) (bool, error) {
	if kind != core.ReorgKindDeepReorg || journalUID == "" {
		return false, nil
	}
	journalID, err := uidToPG(journalUID)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return false, nil // not a journal uid: nothing reversed it
		}
		return false, fmt.Errorf("journal uid: %w", err)
	}
	reversed, err := s.q.JournalFullyReversed(ctx, journalID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("journal reversal status: %w", err)
	}
	return reversed, nil
}

// HasOpenReorg reports whether (bookingUID, kind) has an unresolved anomaly
// row. service.Onchain uses it to keep rechecking a booking whose anomaly is
// still open even after it falls outside the recheck window -- the window is
// a cost bound on FINDING anomalies, not a licence to stop reporting one
// already found.
func (s *DepositReorgStore) HasOpenReorg(ctx context.Context, kind, bookingUID string) (bool, error) {
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		// A malformed uid cannot name a row; uidToPG already maps that to
		// ErrNotFound. "No open anomaly" is the truthful answer, and the
		// caller's own metadata parsing would have rejected it first.
		if errors.Is(err, core.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("postgres: has open reorg: %w", err)
	}
	_, err = s.q.GetOpenDepositReorg(ctx, sqlcgen.GetOpenDepositReorgParams{
		BookingUid: bookingID,
		Kind:       kind,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("postgres: has open reorg: %w", err)
	}
	return true, nil
}

// ListOpenReorgs returns the oldest still-unresolved anomalies, for on-call
// triage (RUNBOOK §12).
func (s *DepositReorgStore) ListOpenReorgs(ctx context.Context, limit int32) ([]core.DepositReorg, error) {
	rows, err := s.q.ListOpenDepositReorgs(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list open reorgs: %w", err)
	}
	out := make([]core.DepositReorg, len(rows))
	for i, row := range rows {
		out[i] = core.DepositReorg{
			UID:            pgToUID(row.Uid),
			Kind:           row.Kind,
			BookingUID:     pgToUID(row.BookingUid),
			ChainID:        row.ChainID,
			TxHash:         row.TxHash,
			JournalUID:     row.JournalUid,
			DetectedAt:     row.DetectedAt,
			LastSeenAt:     row.LastSeenAt,
			TxIncluded:     row.TxIncluded,
			StateVersion:   row.StateVersion,
			StateChangedAt: row.StateChangedAt,
			ResolvedAt:     row.ResolvedAt,
			Resolution:     row.Resolution,
		}
	}
	return out, nil
}

// RecordReorgObservation records what one recheck of an open anomaly
// concluded: whether its transaction is on the canonical chain. Only a flip
// is written (tx_included, a new state_version, state_changed_at); the same
// conclusion again is a no-op, so a recheck tick that saw nothing new never
// invalidates an operator's close-out (review-deposit R-1). With no open
// row it does nothing -- resolved episodes are history.
func (s *DepositReorgStore) RecordReorgObservation(ctx context.Context, kind, bookingUID string, txIncluded bool) error {
	if kind != core.ReorgKindDeepReorg && kind != core.ReorgKindShallowReorgFailed {
		return fmt.Errorf("postgres: record reorg observation: unknown kind %q: %w", kind, core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: record reorg observation: %w", err)
	}
	if _, err := s.q.RecordDepositReorgObservation(ctx, sqlcgen.RecordDepositReorgObservationParams{
		TxIncluded: txIncluded,
		BookingUid: bookingID,
		Kind:       kind,
	}); err != nil {
		return fmt.Errorf("postgres: record reorg observation: %w", err)
	}
	return nil
}

// ResolveReorg closes out (bookingUID, kind) with an operator's note.
//
// seenStateVersion is the StateVersion of the row the operator decided on
// (from ListOpenReorgs). It changes only when the recheck records the
// opposite conclusion (tx on chain <-> off chain); repeated detections of
// the same conclusion leave it alone. If it moved, the close-out is refused
// with core.ErrConflict and the row stays open: the decision predates the
// newest evidence (F5, 2026-12-21 race audit). Re-list and decide again. The
// comparison is exact, and versions are unique across rows, so a version
// copied from an older episode never closes a newer one. A non-positive
// seenStateVersion is core.ErrInvalidInput.
//
// Returns core.ErrNotFound when there was no open row to close, so a caller
// cannot mistake "already resolved / never existed" for a successful
// close-out.
func (s *DepositReorgStore) ResolveReorg(ctx context.Context, kind, bookingUID, resolution string, seenStateVersion int64) error {
	if seenStateVersion <= 0 {
		return fmt.Errorf("postgres: resolve reorg: the state_version the decision was made on is required: %w", core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: resolve reorg: %w", err)
	}
	affected, err := s.q.ResolveDepositReorg(ctx, sqlcgen.ResolveDepositReorgParams{
		BookingUid:       bookingID,
		Kind:             kind,
		Resolution:       resolution,
		SeenStateVersion: seenStateVersion,
	})
	if err != nil {
		return fmt.Errorf("postgres: resolve reorg: %w", err)
	}
	if affected > 0 {
		return nil
	}
	open, err := s.q.GetOpenDepositReorg(ctx, sqlcgen.GetOpenDepositReorgParams{
		BookingUid: bookingID,
		Kind:       kind,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("postgres: resolve reorg: no open %s anomaly for booking %s: %w", kind, bookingUID, core.ErrNotFound)
		}
		return fmt.Errorf("postgres: resolve reorg: %w", err)
	}
	return fmt.Errorf(
		"postgres: resolve reorg: %s anomaly for booking %s is at state_version %d (tx_included=%t since %s), not the %d this close-out was decided on; re-list and decide again: %w",
		kind, bookingUID, open.StateVersion, open.TxIncluded, open.StateChangedAt.UTC().Format(time.RFC3339Nano), seenStateVersion, core.ErrConflict,
	)
}
