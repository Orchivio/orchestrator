package orchestrator

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/router"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
)

// Store is the persistence port of the orchestrator.
type Store interface {
	// LeaseNext returns the oldest queued run, already set to running with
	// owner and lease end, or nil, nil when nothing is queued.
	LeaseNext(ctx context.Context, workerID string, until time.Time) (*router.Run, error)
	GetRun(ctx context.Context, id uuid.UUID) (*router.Run, error) // nil, nil if unknown
	UpdateRun(ctx context.Context, r router.Run) error
	// UpdateRunUnlessCancelled writes like UpdateRun unless the run has
	// cancel_requested; false then, and nothing is written.
	UpdateRunUnlessCancelled(ctx context.Context, r router.Run) (bool, error)
	// CancelFlagged moves a cancel_requested running or pushing run to
	// cancelled; nil, nil when not flagged or already done by another caller.
	CancelFlagged(ctx context.Context, id uuid.UUID) (*router.Run, error)
	AppendEvent(ctx context.Context, tenant string, runID uuid.UUID, typ string, payload any) error
	AddInput(ctx context.Context, in router.Input) error // agent questions (FromAgent) for the history
	// CancelExpired moves cancel_requested running runs whose lease ended before
	// now to cancelled and returns them, each once.
	CancelExpired(ctx context.Context, now time.Time) ([]router.Run, error)
	// IssuedCredentialIDs lists the credential ids of the run's credentials_issued events.
	IssuedCredentialIDs(ctx context.Context, runID uuid.UUID) ([]string, error)
}

// CodeHost is the tenant's code host adapter.
type CodeHost interface {
	IssueRepoCredentials(ctx context.Context, tenant string, repos []string, write bool) (*pluginv1.RepoCredentials, error)
	OpenPullRequest(ctx context.Context, tenant string, req *pluginv1.OpenPullRequestRequest) (*pluginv1.PullRequest, error)
	router.Revoker
}
