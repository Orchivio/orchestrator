package store

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/admin"
	"github.com/orchivio/orchestrator/internal/router"
	"github.com/orchivio/orchestrator/internal/store/db"
)

// ListProjectRuns pages by (created_at, id) descending; runs without project_id never match.
func (s *Store) ListProjectRuns(ctx context.Context, tenant string, projectID uuid.UUID, f admin.RunFilter, after *admin.RunCursor, limit int) ([]router.Run, error) {
	p := db.ListProjectRunsParams{TenantID: tenant, ProjectID: &projectID, Ticket: f.Ticket, State: f.State, MaxRows: int32(limit)}
	if after != nil {
		p.HasCursor, p.CursorAt, p.CursorID = true, after.CreatedAt, after.ID
	}
	rows, err := s.q.ListProjectRuns(ctx, p)
	if err != nil {
		return nil, err
	}
	runs := make([]router.Run, len(rows))
	for i, row := range rows {
		if runs[i], err = toRun(row); err != nil {
			return nil, err
		}
	}
	return runs, nil
}

// GetProjectRun is ErrNotFound unless the run exists with this tenant and project_id.
func (s *Store) GetProjectRun(ctx context.Context, tenant string, projectID, runID uuid.UUID) (router.Run, []admin.RunEvent, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return router.Run{}, nil, err
	}
	if run == nil || run.Tenant != tenant || run.ProjectID != projectID {
		return router.Run{}, nil, fmt.Errorf("run %s in project %s: %w", runID, projectID, admin.ErrNotFound)
	}
	events, err := s.ListEvents(ctx, runID)
	if err != nil {
		return router.Run{}, nil, err
	}
	return *run, events, nil
}

// CancelRun ends a queued, classifying or waiting run now and flags a running
// or pushing one for its worker; nil, nil when the run is unknown or finished.
func (s *Store) CancelRun(ctx context.Context, id uuid.UUID) (*router.Run, error) {
	row, err := s.q.CancelRun(ctx, db.CancelRunParams{ID: id, UpdatedAt: s.now()})
	return runOrNil(row, err)
}

// CancelFlagged moves a flagged running or pushing run to cancelled; nil, nil
// when it is not flagged or another caller already did.
func (s *Store) CancelFlagged(ctx context.Context, id uuid.UUID) (*router.Run, error) {
	row, err := s.q.CancelFlagged(ctx, db.CancelFlaggedParams{ID: id, UpdatedAt: s.now()})
	return runOrNil(row, err)
}

// CancelExpired moves flagged running runs whose lease ended at now to cancelled
// and returns them; each run is returned once.
func (s *Store) CancelExpired(ctx context.Context, now time.Time) ([]router.Run, error) {
	rows, err := s.q.CancelExpired(ctx, now)
	if err != nil {
		return nil, err
	}
	runs := make([]router.Run, len(rows))
	for i, row := range rows {
		if runs[i], err = toRun(row); err != nil {
			return nil, err
		}
	}
	return runs, nil
}
