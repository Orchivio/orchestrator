// Package grpcapi exposes the orchestrator to workers over gRPC.
package grpcapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/orchestrator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
)

const (
	contractVersion = "worker.v1"
	// featureSandboxRuntime marks a worker that runs agents in the leased sandbox runtime.
	featureSandboxRuntime = "sandbox-runtime"
	// defaultCancelPoll is how often an open ReportEvents stream looks for a
	// cancel request while the worker sends nothing.
	defaultCancelPoll = 2 * time.Second
)

// Worker implements workerv1.WorkerServiceServer.
type Worker struct {
	workerv1.UnimplementedWorkerServiceServer
	orch       *orchestrator.Orchestrator
	cancelPoll time.Duration
}

// NewWorker returns the worker API backed by orch.
func NewWorker(orch *orchestrator.Orchestrator) *Worker {
	return &Worker{orch: orch, cancelPoll: defaultCancelPoll}
}

func (w *Worker) Register(_ context.Context, req *workerv1.RegisterRequest) (*workerv1.RegisterResponse, error) {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return nil, err
	}
	if req.GetContractVersion() != contractVersion {
		return nil, status.Errorf(codes.FailedPrecondition, "unsupported contract version %q, want %q", req.GetContractVersion(), contractVersion)
	}
	if !slices.Contains(req.GetFeatures(), featureSandboxRuntime) {
		return nil, status.Errorf(codes.FailedPrecondition, "worker lacks required feature %q", featureSandboxRuntime)
	}
	slog.Info("worker registered", "worker", req.GetWorkerId(), "capacity", req.GetCapacity())
	return &workerv1.RegisterResponse{}, nil
}

func (w *Worker) LeaseRun(ctx context.Context, req *workerv1.LeaseRunRequest) (*workerv1.LeaseRunResponse, error) {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return nil, err
	}
	a, err := w.orch.Lease(ctx, req.GetWorkerId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &workerv1.LeaseRunResponse{Run: a}, nil
}

// ReportEvents stores the worker's events. When the run is to stop, it ends
// the stream with CANCELLED: on the next event, or within cancelPoll while the
// worker is silent. Recv runs in its own goroutine so the poll can interrupt it;
// returning cancels the stream context, which ends that Recv.
func (w *Worker) ReportEvents(stream workerv1.WorkerService_ReportEventsServer) error {
	ctx := stream.Context()
	reqs := make(chan *workerv1.ReportEventsRequest)
	recvErr := make(chan error, 1)
	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				recvErr <- err
				return
			}
			select {
			case reqs <- req:
			case <-ctx.Done():
				return
			}
		}
	}()
	poll := time.NewTicker(w.cancelPoll)
	defer poll.Stop()
	var last *workerv1.ReportEventsRequest // the stream's run, once known
	for {
		select {
		case err := <-recvErr:
			if errors.Is(err, io.EOF) {
				return stream.SendAndClose(&workerv1.ReportEventsResponse{})
			}
			return err
		case req := <-reqs:
			if err := w.recordEvent(ctx, req); err != nil {
				return err
			}
			last = req
		case <-poll.C:
			if last == nil {
				continue
			}
			runID, _ := uuid.Parse(last.GetRunId()) // recordEvent accepted it
			if err := w.orch.CheckRun(ctx, last.GetWorkerId(), runID); err != nil {
				return streamStatus(err)
			}
		}
	}
}

func (w *Worker) recordEvent(ctx context.Context, req *workerv1.ReportEventsRequest) error {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return err
	}
	runID, err := uuid.Parse(req.GetRunId())
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "run id: %v", err)
	}
	err = w.orch.RecordEvent(ctx, req.GetWorkerId(), runID, req.GetEvent())
	if errors.Is(err, orchestrator.ErrInvalidEvent) {
		// one bad event must not drop the rest of the run's events
		slog.Warn("skipping invalid event", "worker", req.GetWorkerId(), "run", runID, "error", err)
		return nil
	}
	if err != nil {
		return streamStatus(err)
	}
	return nil
}

// streamStatus is toStatus, except that a cancel request ends the stream with CANCELLED.
func streamStatus(err error) error {
	if errors.Is(err, orchestrator.ErrCancelRequested) {
		return status.Error(codes.Canceled, err.Error())
	}
	return toStatus(err)
}

func (w *Worker) GetRepoCredentials(ctx context.Context, req *workerv1.GetRepoCredentialsRequest) (*pluginv1.RepoCredentials, error) {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return nil, err
	}
	runID, err := uuid.Parse(req.GetRunId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "run id: %v", err)
	}
	creds, err := w.orch.Credentials(ctx, req.GetWorkerId(), runID, req.GetWrite())
	if err != nil {
		return nil, toStatus(err)
	}
	return creds, nil
}

// GetRouteCredentials hands route secrets to the lease owner only.
func (w *Worker) GetRouteCredentials(ctx context.Context, req *workerv1.GetRouteCredentialsRequest) (*workerv1.GetRouteCredentialsResponse, error) {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return nil, err
	}
	runID, err := uuid.Parse(req.GetRunId())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "run id: %v", err)
	}
	creds, err := w.orch.RouteCredentials(ctx, req.GetWorkerId(), runID)
	if err != nil {
		return nil, toStatus(err)
	}
	return &workerv1.GetRouteCredentialsResponse{Credentials: creds}, nil
}

func (w *Worker) CompleteRun(ctx context.Context, req *workerv1.CompleteRunRequest) (*workerv1.CompleteRunResponse, error) {
	if err := requireWorker(req.GetWorkerId()); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(req.GetRunId()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "run id: %v", err)
	}
	if err := w.orch.Complete(ctx, req); err != nil {
		return nil, toStatus(err)
	}
	return &workerv1.CompleteRunResponse{}, nil
}

func toStatus(err error) error {
	switch {
	case errors.Is(err, orchestrator.ErrNotLeaseOwner), errors.Is(err, orchestrator.ErrWriteNotAllowed),
		errors.Is(err, orchestrator.ErrBranchMismatch):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, orchestrator.ErrInvalidOutcome), errors.Is(err, orchestrator.ErrInvalidEvent):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, orchestrator.ErrCancelRequested):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		slog.Error("worker api error", "error", err)
		return status.Error(codes.Internal, "internal error")
	}
}

func requireWorker(id string) error {
	if id == "" {
		return status.Error(codes.InvalidArgument, "worker id is required")
	}
	return nil
}
