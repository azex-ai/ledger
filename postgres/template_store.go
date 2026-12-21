package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/azex-ai/ledger/core"
	"github.com/azex-ai/ledger/postgres/sqlcgen"
)

var _ core.TemplateStore = (*TemplateStore)(nil)

// TemplateStore implements core.TemplateStore using PostgreSQL.
//
// In pool mode (constructed via NewTemplateStore), CreateTemplate starts and
// commits its own transaction. In tx mode (bound via withDB), it writes into
// the caller's transaction — commit/rollback is the caller's responsibility.
type TemplateStore struct {
	// pool is non-nil only in pool mode. Nil signals tx mode.
	pool *pgxpool.Pool
	q    *sqlcgen.Queries
	dims *dimCache
}

// NewTemplateStore creates a new TemplateStore.
func NewTemplateStore(pool *pgxpool.Pool) *TemplateStore {
	return &TemplateStore{
		pool: pool,
		q:    sqlcgen.New(pool),
		dims: dimCacheFor(pool),
	}
}

// WithDB returns a clone of the TemplateStore bound to an existing transaction.
func (s *TemplateStore) WithDB(db DBTX) *TemplateStore {
	return &TemplateStore{
		pool: nil, // tx mode
		q:    sqlcgen.New(db),
		dims: dimCacheForTx(s.dims),
	}
}

// CreateTemplate inserts a template with its lines in a transaction.
//
// In pool mode a new transaction is started and committed here.
// In tx mode (bound via withDB) the writes participate in the caller's
// transaction; commit/rollback is the caller's responsibility.
func (s *TemplateStore) CreateTemplate(ctx context.Context, input core.TemplateInput) (*core.EntryTemplate, error) {
	if err := input.Validate(); err != nil {
		return nil, fmt.Errorf("postgres: create template: %w", err)
	}

	if s.pool == nil {
		// Tx mode: write directly into caller's transaction.
		return s.createTemplateWithQueries(ctx, s.q, input)
	}

	// Pool mode: own the transaction lifecycle.
	tx, err := beginReadCommitted(ctx, s.pool)
	if err != nil {
		return nil, fmt.Errorf("postgres: create template: begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	result, err := s.createTemplateWithQueries(ctx, s.q.WithTx(tx), input)
	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("postgres: create template: commit: %w", err)
	}

	return result, nil
}

func (s *TemplateStore) createTemplateWithQueries(ctx context.Context, qtx *sqlcgen.Queries, input core.TemplateInput) (*core.EntryTemplate, error) {
	jt, err := s.dims.jtByUIDOrErr(ctx, qtx, input.JournalTypeUID)
	if err != nil {
		return nil, fmt.Errorf("postgres: create template: %w", err)
	}
	tmpl, err := qtx.CreateTemplate(ctx, sqlcgen.CreateTemplateParams{
		Code:          input.Code,
		Name:          input.Name,
		JournalTypeID: jt.ID,
		Uid:           newUID(),
	})
	if err != nil {
		return nil, wrapStoreError("postgres: create template: insert", err)
	}

	sqlcLines := make([]sqlcgen.EntryTemplateLine, len(input.Lines))
	for i, l := range input.Lines {
		classDim, err := s.dims.classByUIDOrErr(ctx, qtx, l.ClassificationUID)
		if err != nil {
			return nil, fmt.Errorf("postgres: create template: line[%d]: %w", i, err)
		}
		line, err := qtx.CreateTemplateLine(ctx, sqlcgen.CreateTemplateLineParams{
			TemplateID:       tmpl.ID,
			ClassificationID: classDim.ID,
			EntryType:        string(l.EntryType),
			HolderRole:       string(l.HolderRole),
			AmountKey:        l.AmountKey,
			SortOrder:        int32(l.SortOrder),
		})
		if err != nil {
			return nil, wrapStoreError(fmt.Sprintf("postgres: create template: insert line[%d]", i), err)
		}
		sqlcLines[i] = line
	}

	return templateFromRow(ctx, s.dims, qtx, tmpl, sqlcLines)
}

// DeactivateTemplate marks a template as inactive. The flag is enforced in
// core.EntryTemplate.Render, so this has always had teeth -- unlike its
// three sibling Deactivate* methods before B-X1.
//
// Returns core.ErrNotFound when uid matches nothing; it used to return nil,
// reporting success for a row it never touched.
func (s *TemplateStore) DeactivateTemplate(ctx context.Context, uid string) error {
	pgUID, err := uidToPG(uid)
	if err != nil {
		return err
	}
	rows, err := s.q.DeactivateTemplate(ctx, pgUID)
	if err != nil {
		return wrapStoreError("postgres: deactivate template", err)
	}
	if rows == 0 {
		return fmt.Errorf("postgres: deactivate template %q: %w", uid, core.ErrNotFound)
	}
	return nil
}

// GetTemplate retrieves a template by code with its lines.
func (s *TemplateStore) GetTemplate(ctx context.Context, code string) (*core.EntryTemplate, error) {
	tmpl, err := s.q.GetTemplateByCode(ctx, code)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("postgres: get template: %q: %w", code, core.ErrNotFound)
		}
		return nil, fmt.Errorf("postgres: get template: %w", err)
	}

	lines, err := s.q.GetTemplateLines(ctx, tmpl.ID)
	if err != nil {
		return nil, fmt.Errorf("postgres: get template: lines: %w", err)
	}

	return templateFromRow(ctx, s.dims, s.q, tmpl, lines)
}

// ListTemplates returns templates, optionally filtering to active only.
func (s *TemplateStore) ListTemplates(ctx context.Context, activeOnly bool) ([]core.EntryTemplate, error) {
	rows, err := s.q.ListTemplates(ctx, activeOnly)
	if err != nil {
		return nil, fmt.Errorf("postgres: list templates: %w", err)
	}

	result := make([]core.EntryTemplate, len(rows))
	for i, row := range rows {
		lines, err := s.q.GetTemplateLines(ctx, row.ID)
		if err != nil {
			return nil, fmt.Errorf("postgres: list templates: lines for %d: %w", row.ID, err)
		}
		t, err := templateFromRow(ctx, s.dims, s.q, row, lines)
		if err != nil {
			return nil, err
		}
		result[i] = *t
	}
	return result, nil
}
