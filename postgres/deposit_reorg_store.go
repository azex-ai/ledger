package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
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
// With no row at all it opens the anomaly's first episode.
//
// With no open row but an earlier, resolved episode it writes nothing
// (review-deposit R-3, migration 038). Whether a detection after a close-out
// is a new episode depends on what was observed, not on the fact of a
// detection: the resolved row keeps the tx_included it was closed on, and
// only an observation that contradicts it reopens the anomaly --
// RecordReorgObservation's job, which the recheck calls on every
// observation. Before, any detection after a close-out reopened unless the
// credit was fully reversed, so an accepted loss, a judged false positive or
// a partial reversal reopened on every tick while the booking stayed inside
// its recheck window.
//
// Two statements, not one: the bump is an UPDATE, which waits out a
// concurrent close-out and then sees it committed, so a detection racing a
// resolve does not reopen from a stale snapshot; the insert runs in a fresh
// snapshot that sees the close-out.
func (s *DepositReorgStore) RecordReorg(ctx context.Context, kind, bookingUID string, chainID int64, txHash, journalUID string) error {
	if kind != core.ReorgKindDeepReorg && kind != core.ReorgKindShallowReorgFailed {
		return fmt.Errorf("postgres: record reorg: unknown kind %q: %w", kind, core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	bumped, err := s.q.BumpOpenDepositReorg(ctx, sqlcgen.BumpOpenDepositReorgParams{
		BookingUid: bookingID,
		Kind:       kind,
	})
	if err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	if bumped > 0 {
		return nil
	}
	if _, err := s.q.RecordDepositReorg(ctx, sqlcgen.RecordDepositReorgParams{
		Uid:        newUID(),
		Kind:       kind,
		BookingUid: bookingID,
		ChainID:    chainID,
		TxHash:     txHash,
		JournalUid: journalUID,
	}); err != nil {
		return fmt.Errorf("postgres: record reorg: %w", err)
	}
	return nil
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
			Disposition:    core.ReorgDisposition(row.Disposition),
		}
	}
	return out, nil
}

// RecordReorgObservation records what one recheck concluded about an
// anomaly's transaction: whether it is on the canonical chain.
//
//   - Open row: only a flip is written (tx_included, a new state_version,
//     state_changed_at); the same conclusion again is a no-op, so a recheck
//     tick that saw nothing new never invalidates an operator's close-out
//     (review-deposit R-1).
//   - No open row, resolved episode(s): the latest resolved row's
//     tx_included is the conclusion its close-out was decided on (frozen,
//     migration 038). An observation that contradicts it opens a new
//     episode at the observed conclusion -- the tx came back after a
//     close-out decided on "gone", or left again after one decided on
//     "back" (I-63). The same conclusion again opens nothing.
//   - No row at all: nothing. An anomaly is first opened by a detection
//     (RecordReorg), never by an observation, so offering every in-window
//     "still on chain" observation here costs one indexed probe and records
//     nothing for a booking that never had an anomaly.
//
// Two statements for the same reason as RecordReorg: the flip UPDATE waits
// out a concurrent close-out, and the reopen INSERT runs in a snapshot that
// sees it.
func (s *DepositReorgStore) RecordReorgObservation(ctx context.Context, kind, bookingUID string, txIncluded bool) error {
	if kind != core.ReorgKindDeepReorg && kind != core.ReorgKindShallowReorgFailed {
		return fmt.Errorf("postgres: record reorg observation: unknown kind %q: %w", kind, core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: record reorg observation: %w", err)
	}
	flipped, err := s.q.RecordDepositReorgObservation(ctx, sqlcgen.RecordDepositReorgObservationParams{
		TxIncluded: txIncluded,
		BookingUid: bookingID,
		Kind:       kind,
	})
	if err != nil {
		return fmt.Errorf("postgres: record reorg observation: %w", err)
	}
	if flipped > 0 {
		return nil
	}
	if _, err := s.q.ReopenDepositReorg(ctx, sqlcgen.ReopenDepositReorgParams{
		Uid:        newUID(),
		TxIncluded: txIncluded,
		BookingUid: bookingID,
		Kind:       kind,
	}); err != nil {
		return fmt.Errorf("postgres: record reorg observation: reopen: %w", err)
	}
	return nil
}

// ResolveReorg closes out (bookingUID, kind) with what was done about it:
// disposition (machine-readable, required) and resolution (the operator's
// note).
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
// The closed row keeps the TxIncluded it was decided on (frozen, migration
// 038); a later observation reopens the anomaly only if it contradicts that
// (RecordReorgObservation). disposition must be valid for kind
// (core.ReorgDisposition.ValidFor), else core.ErrInvalidInput; there is no
// default. core.ReorgDispositionReversed additionally requires a reversal
// journal of the anomaly's JournalUID to exist (core.ErrInvalidInput
// otherwise): "reversed" is a claim about the ledger, so the ledger is
// asked. The disposition never affects reopening.
//
// Returns core.ErrNotFound when there was no open row to close, so a caller
// cannot mistake "already resolved / never existed" for a successful
// close-out.
func (s *DepositReorgStore) ResolveReorg(ctx context.Context, kind, bookingUID string, disposition core.ReorgDisposition, resolution string, seenStateVersion int64) error {
	if seenStateVersion <= 0 {
		return fmt.Errorf("postgres: resolve reorg: the state_version the decision was made on is required: %w", core.ErrInvalidInput)
	}
	if !disposition.ValidFor(kind) {
		return fmt.Errorf("postgres: resolve reorg: disposition %q is not valid for kind %q: %w", disposition, kind, core.ErrInvalidInput)
	}
	bookingID, err := uidToPG(bookingUID)
	if err != nil {
		return fmt.Errorf("postgres: resolve reorg: %w", err)
	}
	if disposition == core.ReorgDispositionReversed {
		if err := s.requireReversal(ctx, kind, bookingUID, bookingID); err != nil {
			return fmt.Errorf("postgres: resolve reorg: %w", err)
		}
	}
	affected, err := s.q.ResolveDepositReorg(ctx, sqlcgen.ResolveDepositReorgParams{
		BookingUid:       bookingID,
		Kind:             kind,
		Resolution:       resolution,
		Disposition:      string(disposition),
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

// requireReversal checks that the open anomaly's journal has at least one
// reversal journal. Journals are append-only and a reversal cannot be
// withdrawn, so checking before the close-out's UPDATE leaves no window in
// which the claim becomes false.
func (s *DepositReorgStore) requireReversal(ctx context.Context, kind, bookingUID string, bookingID pgtype.UUID) error {
	open, err := s.q.GetOpenDepositReorg(ctx, sqlcgen.GetOpenDepositReorgParams{
		BookingUid: bookingID,
		Kind:       kind,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("no open %s anomaly for booking %s: %w", kind, bookingUID, core.ErrNotFound)
		}
		return err
	}
	if open.JournalUid == "" {
		return fmt.Errorf("disposition %q: the anomaly names no journal to have been reversed: %w", core.ReorgDispositionReversed, core.ErrInvalidInput)
	}
	journalID, err := uidToPG(open.JournalUid)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			return fmt.Errorf("disposition %q: the anomaly's journal_uid %q is not a journal uid: %w", core.ReorgDispositionReversed, open.JournalUid, core.ErrInvalidInput)
		}
		return fmt.Errorf("journal uid: %w", err)
	}
	reversed, err := s.q.JournalHasReversal(ctx, journalID)
	if err != nil {
		return fmt.Errorf("journal reversal status: %w", err)
	}
	if !reversed {
		return fmt.Errorf("disposition %q: journal %s has no reversal journal; post it first (RUNBOOK §12) or close out with another disposition: %w", core.ReorgDispositionReversed, open.JournalUid, core.ErrInvalidInput)
	}
	return nil
}
