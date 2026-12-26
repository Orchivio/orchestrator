package grpcapi

import (
	"context"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/config"
	"github.com/orchivio/orchestrator/internal/orchestrator"
	"github.com/orchivio/orchestrator/internal/router"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
)

func testConfig() *config.Config {
	return &config.Config{Tenants: map[string]config.Tenant{"acme": {
		Name:     "acme",
		Tracker:  config.AdapterRef{Name: "linear", Address: "x"},
		CodeHost: config.AdapterRef{Name: "github", Address: "y"},
		Profiles: map[string]config.Profile{"default": {Runtime: "claude-code", Model: "m", MaxDuration: 20 * time.Minute}},
		Projects: []config.Project{{
			Name: "demo", TrackerKey: "ORC", Profile: "default",
			Repos:      []config.Repo{{Slug: "a/b", BaseBranch: "main", AllowedPaths: []string{"src/"}}},
			Milestones: config.DefaultMilestones(),
		}},
	}}}
}

type store struct {
	runs map[uuid.UUID]*router.Run

	mu       sync.Mutex
	events   []string
	appended chan string // when set, gets each stored event type
}

func (s *store) LeaseNext(_ context.Context, w string, until time.Time) (*router.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		if r.State == router.StateQueued {
			r.State, r.LeaseOwner, r.LeaseUntil = router.StateRunning, w, &until
			c := *r
			return &c, nil
		}
	}
	return nil, nil
}
func (s *store) GetRun(_ context.Context, id uuid.UUID) (*router.Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[id]; r != nil {
		c := *r
		return &c, nil
	}
	return nil, nil
}
func (s *store) UpdateRun(_ context.Context, r router.Run) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[r.ID] = &r
	return nil
}
func (s *store) requestCancel(id uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[id].CancelRequested = true
}
func (s *store) CancelExpired(context.Context, time.Time) ([]router.Run, error)   { return nil, nil }
func (s *store) AddInput(context.Context, router.Input) error                     { return nil }
func (s *store) IssuedCredentialIDs(context.Context, uuid.UUID) ([]string, error) { return nil, nil }
func (s *store) AppendEvent(_ context.Context, _ string, _ uuid.UUID, typ string, _ any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, typ)
	if s.appended != nil {
		s.appended <- typ
	}
	return nil
}
func (s *store) UpdateRunUnlessCancelled(ctx context.Context, r router.Run) (bool, error) {
	return true, s.UpdateRun(ctx, r)
}
func (s *store) CancelFlagged(context.Context, uuid.UUID) (*router.Run, error) { return nil, nil }

type host struct{}

func (host) IssueRepoCredentials(context.Context, string, []string, bool) (*pluginv1.RepoCredentials, error) {
	return &pluginv1.RepoCredentials{Token: "t"}, nil
}
func (host) RevokeRepoCredentials(context.Context, string, string) error { return nil }
func (host) OpenPullRequest(context.Context, string, *pluginv1.OpenPullRequestRequest) (*pluginv1.PullRequest, error) {
	return &pluginv1.PullRequest{}, nil
}

type tracker struct{}

func (tracker) SetStatus(context.Context, string, string, string) error { return nil }

func (tracker) AdapterName(context.Context, string) (string, error) { return "fake", nil }

func (tracker) GetTicket(context.Context, string, string) (*pluginv1.Ticket, error) {
	return &pluginv1.Ticket{Title: "T"}, nil
}

type reporter struct{}

func (reporter) Milestone(context.Context, router.Run, string, string) error { return nil }
func (reporter) Notice(context.Context, string, string, string) error        { return nil }

func setup(t *testing.T) (workerv1.WorkerServiceClient, uuid.UUID) {
	t.Helper()
	c, id, _ := setupWithStore(t)
	return c, id
}

func setupWithStore(t *testing.T) (workerv1.WorkerServiceClient, uuid.UUID, *store) {
	t.Helper()
	cfg, err := config.NewSync(context.Background(), config.Static{Config: testConfig()}, time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	run := &router.Run{ID: uuid.New(), Tenant: "acme", Project: "ORC", TicketRef: "ORC-1", Kind: "question",
		State: router.StateQueued, Repos: []string{"a/b"}}
	st := &store{runs: map[uuid.UUID]*router.Run{run.ID: run}}
	o := orchestrator.New(cfg, st, host{}, tracker{}, reporter{}, func(context.Context, uuid.UUID) error { return nil },
		time.Now, time.Hour)
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	worker := NewWorker(o)
	worker.cancelPoll = 10 * time.Millisecond
	workerv1.RegisterWorkerServiceServer(srv, worker)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return workerv1.NewWorkerServiceClient(conn), run.ID, st
}

func TestLeaseRunRoundTrip(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	resp, err := c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	if err != nil || resp.GetRun().GetRunId() != id.String() || resp.GetRun().GetTicketTitle() != "T" {
		t.Fatalf("LeaseRun = %v, %v", resp, err)
	}
	resp, err = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	if err != nil || resp.GetRun() != nil {
		t.Fatalf("second LeaseRun = %v, %v", resp, err)
	}
}

func TestCompleteRunForeignWorkerPermissionDenied(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	if _, err := c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"}); err != nil {
		t.Fatal(err)
	}
	_, err := c.CompleteRun(ctx, &workerv1.CompleteRunRequest{RunId: id.String(), WorkerId: "evil", Outcome: workerv1.CompleteRunRequest_ANSWERED})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v", err)
	}
	if _, err := c.CompleteRun(ctx, &workerv1.CompleteRunRequest{RunId: "x", WorkerId: "w1"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad id: %v", err)
	}
	_, err = c.CompleteRun(ctx, &workerv1.CompleteRunRequest{RunId: id.String(), WorkerId: "w1", Outcome: workerv1.CompleteRunRequest_ANSWERED, Text: "a"})
	if err != nil {
		t.Errorf("owner complete: %v", err)
	}
}

func TestWriteCredentialsForQuestionPermissionDenied(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	_, err := c.GetRepoCredentials(ctx, &workerv1.GetRepoCredentialsRequest{RunId: id.String(), WorkerId: "w1", Write: true})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v", err)
	}
}

func TestRegisterChecksContractVersion(t *testing.T) {
	c, _ := setup(t)
	ctx := context.Background()
	if _, err := c.Register(ctx, &workerv1.RegisterRequest{WorkerId: "w", ContractVersion: "worker.v1", Features: sandboxFeature}); err != nil {
		t.Errorf("ok version: %v", err)
	}
	if _, err := c.Register(ctx, &workerv1.RegisterRequest{WorkerId: "w", ContractVersion: "v0"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("bad version: %v", err)
	}
}

var sandboxFeature = []string{"sandbox-runtime"}

func TestRegisterRequiresSandboxFeature(t *testing.T) {
	c, _ := setup(t)
	ctx := context.Background()
	if _, err := c.Register(ctx, &workerv1.RegisterRequest{WorkerId: "w", ContractVersion: "worker.v1"}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("without feature: %v", err)
	}
	if _, err := c.Register(ctx, &workerv1.RegisterRequest{WorkerId: "w", ContractVersion: "worker.v1", Features: sandboxFeature}); err != nil {
		t.Errorf("with feature: %v", err)
	}
}

func TestGetRouteCredentialsForeignWorkerPermissionDenied(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	if _, err := c.GetRouteCredentials(ctx, &workerv1.GetRouteCredentialsRequest{RunId: id.String(), WorkerId: "evil"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("foreign: %v", err)
	}
	if _, err := c.GetRouteCredentials(ctx, &workerv1.GetRouteCredentialsRequest{RunId: "x", WorkerId: "w1"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad id: %v", err)
	}
	if _, err := c.GetRouteCredentials(ctx, &workerv1.GetRouteCredentialsRequest{RunId: id.String(), WorkerId: "w1"}); err != nil {
		t.Errorf("owner: %v", err)
	}
}

func TestReportEventsStreamStoresAndDeniesForeign(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	stream, err := c.ReportEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev := &pluginv1.AgentEvent{Type: "message", Text: "hi"}
	_ = stream.Send(&workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "w1", Event: ev})
	if _, err := stream.CloseAndRecv(); err != nil {
		t.Fatalf("owner stream: %v", err)
	}
	stream, _ = c.ReportEvents(ctx)
	_ = stream.Send(&workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "evil", Event: ev})
	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("foreign stream: %v", err)
	}
}

func TestEmptyWorkerIDInvalidArgument(t *testing.T) {
	c, id := setup(t)
	ctx := context.Background()
	if _, err := c.LeaseRun(ctx, &workerv1.LeaseRunRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("LeaseRun: %v", err)
	}
	if _, err := c.Register(ctx, &workerv1.RegisterRequest{ContractVersion: "worker.v1"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("Register: %v", err)
	}
	if _, err := c.GetRepoCredentials(ctx, &workerv1.GetRepoCredentialsRequest{RunId: id.String()}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("GetRepoCredentials: %v", err)
	}
	if _, err := c.CompleteRun(ctx, &workerv1.CompleteRunRequest{RunId: id.String()}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CompleteRun: %v", err)
	}
}

func TestBadEventTypeSkippedStreamContinues(t *testing.T) {
	c, id, testStore := setupWithStore(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	stream, _ := c.ReportEvents(ctx)
	_ = stream.Send(&workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "w1", Event: &pluginv1.AgentEvent{Type: "evil"}})
	_ = stream.Send(&workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "w1", Event: &pluginv1.AgentEvent{Type: "message", Text: "hi"}})
	if _, err := stream.CloseAndRecv(); err != nil {
		t.Fatalf("stream: %v", err)
	}
	testStore.mu.Lock()
	defer testStore.mu.Unlock()
	if strings.Join(testStore.events, ",") != "run.state,message" { // lease state, then only the valid event
		t.Fatalf("events = %v", testStore.events)
	}
}

func TestCancelRunningRunRequestsWorkerStop(t *testing.T) {
	c, id, testStore := setupWithStore(t)
	ctx := context.Background()
	if _, err := c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"}); err != nil {
		t.Fatal(err)
	}
	testStore.mu.Lock()
	testStore.appended = make(chan string, 1)
	testStore.mu.Unlock()
	stream, err := c.ReportEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev := &workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "w1", Event: &pluginv1.AgentEvent{Type: "message", Text: "hi"}}
	if err := stream.Send(ev); err != nil {
		t.Fatal(err)
	}
	if typ := <-testStore.appended; typ != "message" { // stored while not cancelled: only the poll can end the stream now
		t.Fatalf("stored %s", typ)
	}
	testStore.requestCancel(id)

	err = stream.RecvMsg(&workerv1.ReportEventsResponse{}) // the stream stays open: no CloseSend
	if status.Code(err) != codes.Canceled {
		t.Fatalf("stream end = %v, want Canceled", err)
	}
}

func TestCancelRequestedRunEndsStreamOnNextEvent(t *testing.T) {
	c, id, testStore := setupWithStore(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	testStore.requestCancel(id)
	stream, _ := c.ReportEvents(ctx)
	_ = stream.Send(&workerv1.ReportEventsRequest{RunId: id.String(), WorkerId: "w1", Event: &pluginv1.AgentEvent{Type: "message", Text: "hi"}})

	if _, err := stream.CloseAndRecv(); status.Code(err) != codes.Canceled {
		t.Fatalf("stream end = %v, want Canceled", err)
	}
}

func TestCredentialsOfCancelRequestedRunFailedPrecondition(t *testing.T) {
	c, id, testStore := setupWithStore(t)
	ctx := context.Background()
	_, _ = c.LeaseRun(ctx, &workerv1.LeaseRunRequest{WorkerId: "w1"})
	testStore.requestCancel(id)

	_, err := c.GetRepoCredentials(ctx, &workerv1.GetRepoCredentialsRequest{RunId: id.String(), WorkerId: "w1"})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v", err)
	}
}
