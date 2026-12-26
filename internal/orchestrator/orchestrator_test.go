package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/catalog"
	"github.com/orchivio/orchestrator/internal/config"
	"github.com/orchivio/orchestrator/internal/router"
	"google.golang.org/protobuf/encoding/protojson"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
)

const branch = "orchivio/orc-12-abcd"

func testConfig() *config.Config {
	return &config.Config{Tenants: map[string]config.Tenant{"acme": {
		Name:     "acme",
		Tracker:  config.AdapterRef{Name: "linear", Address: "localhost:7101"},
		CodeHost: config.AdapterRef{Name: "github", Address: "localhost:7201"},
		Profiles: map[string]config.Profile{"default": {Runtime: "claude-code", Model: "m1", Instructions: "be nice", MaxDuration: 20 * time.Minute}},
		Projects: []config.Project{{
			Name: "demo", TrackerKey: "ORC", Profile: "default",
			Repos: []config.Repo{
				{Slug: "soemii/a", BaseBranch: "main", AllowedPaths: []string{"src/", "docs/"}},
				{Slug: "soemii/b", BaseBranch: "develop", AllowedPaths: []string{"src/"}},
			},
			MaxDiffLines: 300,
			Milestones:   config.DefaultMilestones(),
			StatusMap:    map[string]string{"running": "In Progress", "succeeded": "In Review"},
		}},
	}}}
}

type fakeStore struct {
	mu         sync.Mutex
	runs       map[uuid.UUID]*router.Run
	onAddInput func() // runs inside AddInput, e.g. to cancel mid-completion
	queue      []uuid.UUID
	events     []event
	inputs     []router.Input
	failUpdate bool
}

func (f *fakeStore) AddInput(_ context.Context, in router.Input) error {
	if f.onAddInput != nil {
		f.onAddInput()
	}
	f.inputs = append(f.inputs, in)
	return nil
}

type event struct {
	typ     string
	payload any
}

func (f *fakeStore) LeaseNext(_ context.Context, w string, until time.Time) (*router.Run, error) {
	if len(f.queue) == 0 {
		return nil, nil
	}
	r := f.runs[f.queue[0]]
	f.queue = f.queue[1:]
	r.State, r.LeaseOwner, r.LeaseUntil = router.StateRunning, w, &until
	c := *r
	return &c, nil
}
func (f *fakeStore) GetRun(_ context.Context, id uuid.UUID) (*router.Run, error) {
	if r, ok := f.runs[id]; ok {
		c := *r
		return &c, nil
	}
	return nil, nil
}
func (f *fakeStore) UpdateRun(ctx context.Context, r router.Run) error {
	if f.failUpdate {
		return errors.New("db down")
	}
	if err := ctx.Err(); err != nil { // like the real store
		return err
	}
	c := r
	if old, ok := f.runs[r.ID]; ok {
		c.CancelRequested = old.CancelRequested // like the real store, UpdateRun never writes the flag
	}
	f.runs[r.ID] = &c
	return nil
}
func (f *fakeStore) UpdateRunUnlessCancelled(ctx context.Context, r router.Run) (bool, error) {
	if old, ok := f.runs[r.ID]; ok && old.CancelRequested {
		return false, nil
	}
	return true, f.UpdateRun(ctx, r)
}
func (f *fakeStore) CancelFlagged(_ context.Context, id uuid.UUID) (*router.Run, error) {
	r, ok := f.runs[id]
	if !ok || !r.CancelRequested || r.State != router.StateRunning && r.State != router.StatePushing {
		return nil, nil
	}
	r.State = router.StateCancelled
	c := *r
	return &c, nil
}
func (f *fakeStore) AppendEvent(_ context.Context, _ string, _ uuid.UUID, typ string, p any) error {
	f.events = append(f.events, event{typ, p})
	return nil
}

func (f *fakeStore) CancelExpired(_ context.Context, now time.Time) ([]router.Run, error) {
	var out []router.Run
	for _, r := range f.runs {
		if r.State == router.StateRunning && r.CancelRequested && r.LeaseUntil.Before(now) {
			r.State = router.StateCancelled
			out = append(out, *r)
		}
	}
	return out, nil
}

func (f *fakeStore) IssuedCredentialIDs(_ context.Context, _ uuid.UUID) ([]string, error) {
	var ids []string
	for _, e := range f.events {
		if e.typ == eventCredentialsIssued {
			ids = append(ids, e.payload.(map[string]string)["credential_id"])
		}
	}
	return ids, nil
}

type fakeHost struct {
	onPR      func() // runs inside OpenPullRequest, e.g. to cancel while it blocks
	credCalls int
	revoked   []string
	unbounded int // RevokeRepoCredentials calls without deadline
	// heldLock, when set, reports whether a revoke ran under the completion lock.
	heldLock  func() bool
	underLock int
	prs       []*pluginv1.OpenPullRequestRequest
	prErr     error
	failRepo  string
}

func (h *fakeHost) IssueRepoCredentials(context.Context, string, []string, bool) (*pluginv1.RepoCredentials, error) {
	h.credCalls++
	return &pluginv1.RepoCredentials{Token: "t", CredentialId: "c1"}, nil
}
func (h *fakeHost) RevokeRepoCredentials(ctx context.Context, _, id string) error {
	if _, ok := ctx.Deadline(); !ok {
		h.unbounded++
	}
	if h.heldLock != nil && h.heldLock() {
		h.underLock++
	}
	h.revoked = append(h.revoked, id)
	return nil
}
func (h *fakeHost) OpenPullRequest(_ context.Context, _ string, req *pluginv1.OpenPullRequestRequest) (*pluginv1.PullRequest, error) {
	if h.onPR != nil {
		h.onPR()
	}
	if h.prErr != nil {
		return nil, h.prErr
	}
	if req.Repo == h.failRepo {
		return nil, errors.New("422 boom")
	}
	h.prs = append(h.prs, req)
	return &pluginv1.PullRequest{Url: "https://gh/" + req.Repo + "/pull/1"}, nil
}

type fakeTracker struct {
	statuses *[]string
	err      error
}

func (f fakeTracker) SetStatus(_ context.Context, _, _, status string) error {
	if f.statuses != nil {
		*f.statuses = append(*f.statuses, status)
	}
	return f.err
}

func (fakeTracker) AdapterName(context.Context, string) (string, error) { return "fake", nil }

func (fakeTracker) GetTicket(context.Context, string, string) (*pluginv1.Ticket, error) {
	return &pluginv1.Ticket{Title: "Fix it"}, nil
}

type fakeReporter struct{ milestones, notices []string }

func (f *fakeReporter) Milestone(_ context.Context, _ router.Run, m, text string) error {
	f.milestones = append(f.milestones, m+": "+text)
	return nil
}
func (f *fakeReporter) Notice(_ context.Context, _, _, text string) error {
	f.notices = append(f.notices, text)
	return nil
}

type fixture struct {
	o        *Orchestrator
	s        *fakeStore
	host     *fakeHost
	rep      *fakeReporter
	followed []uuid.UUID
	run      router.Run
	now      time.Time
}

func newFixture(t *testing.T, kind string) *fixture {
	t.Helper()
	return newProjectFixture(t, kind, func(*config.Project) {})
}

// newProjectFixture is newFixture with the demo project changed by edit.
func newProjectFixture(t *testing.T, kind string, edit func(*config.Project)) *fixture {
	t.Helper()
	cfg := testConfig()
	edit(&cfg.Tenants["acme"].Projects[0])
	sync, err := config.NewSync(context.Background(), config.Static{Config: cfg}, time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{s: &fakeStore{runs: map[uuid.UUID]*router.Run{}}, host: &fakeHost{}, rep: &fakeReporter{},
		now: time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)}
	f.run = router.Run{ID: uuid.New(), Tenant: "acme", ConversationID: uuid.New(), Project: "ORC", TicketRef: "ORC-12",
		Kind: kind, State: router.StateQueued, Repos: []string{"soemii/a", "soemii/b"}, Branch: branch, Prompt: "do it"}
	r := f.run
	f.s.runs[r.ID] = &r
	f.s.queue = []uuid.UUID{r.ID}
	f.o = New(sync, f.s, f.host, fakeTracker{}, f.rep,
		func(_ context.Context, id uuid.UUID) error { f.followed = append(f.followed, id); return nil },
		func() time.Time { return f.now }, time.Hour)
	return f
}

func (f *fixture) lease(t *testing.T) {
	t.Helper()
	if _, err := f.o.Lease(context.Background(), "w1"); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) complete(w string, o workerv1.CompleteRunRequest_Outcome, text string, pushed map[string]string) error {
	return f.o.Complete(context.Background(), &workerv1.CompleteRunRequest{RunId: f.run.ID.String(), WorkerId: w,
		Outcome: o, Text: text, PushedBranches: pushed, SessionId: "sess-1"})
}

func (f *fixture) state() string { return f.s.runs[f.run.ID].State }

func TestLeaseBuildsAssignment(t *testing.T) {
	f := newFixture(t, "task")
	a, err := f.o.Lease(context.Background(), "w1")
	if err != nil || a == nil {
		t.Fatalf("Lease = %v, %v", a, err)
	}
	if a.RunId != f.run.ID.String() || a.TicketTitle != "Fix it" || a.TicketRef != "ORC-12" || a.Spec.Model != "m1" ||
		a.Spec.Instructions != "be nice" || a.Spec.Prompt != "do it" || a.MaxDiffLines != 300 || a.Kind != "task" {
		t.Errorf("assignment = %v", a)
	}
	if len(a.Repos) != 2 || a.Repos[1].BaseBranch != "develop" {
		t.Errorf("repos = %v", a.Repos)
	}
	if got := strings.Join(a.Repos[0].AllowedPaths, ","); got != "src/,docs/" {
		t.Errorf("allowed paths of soemii/a = %s", got)
	}
	if got := strings.Join(a.Repos[1].AllowedPaths, ","); got != "src/" { // no union: docs/ is not allowed in soemii/b
		t.Errorf("allowed paths of soemii/b = %s", got)
	}
	want := f.now.Add(25 * time.Minute)
	if !a.LeaseUntil.AsTime().Equal(want) || !f.s.runs[f.run.ID].LeaseUntil.Equal(want) {
		t.Errorf("lease until = %v, want %v", a.LeaseUntil.AsTime(), want)
	}
	if len(f.s.events) != 1 || f.s.events[0].typ != "run.state" {
		t.Errorf("events = %v", f.s.events)
	}
}

func TestLeaseEmptyQueueReturnsNil(t *testing.T) {
	f := newFixture(t, "task")
	f.s.queue = nil
	if a, err := f.o.Lease(context.Background(), "w1"); a != nil || err != nil {
		t.Fatalf("Lease = %v, %v", a, err)
	}
}

func TestCompleteRejectsForeignWorker(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	err := f.complete("intruder", workerv1.CompleteRunRequest_ANSWERED, "x", nil)
	if !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("err = %v", err)
	}
	if f.state() != router.StateRunning || len(f.rep.milestones) != 0 || len(f.followed) != 0 {
		t.Errorf("run changed: state=%s", f.state())
	}
}

func TestCompleteRejectsFinishedRun(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	_ = f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "x", nil)
	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "x", nil); !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("err = %v", err)
	}
}

func TestCompleteUnspecifiedOutcomeRejected(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_OUTCOME_UNSPECIFIED, "", nil); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("err = %v", err)
	}
	if f.state() != router.StateRunning {
		t.Errorf("state = %s", f.state())
	}
}

func TestCredentialsWriteDeniedForQuestion(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, true); !errors.Is(err, ErrWriteNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	if f.host.credCalls != 0 {
		t.Error("code host was called")
	}
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, false); err != nil || f.host.credCalls != 1 {
		t.Errorf("read credentials: %v, calls=%d", err, f.host.credCalls)
	}
}

func TestCredentialsForeignWorkerDenied(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "x", f.run.ID, true); !errors.Is(err, ErrNotLeaseOwner) || f.host.credCalls != 0 {
		t.Fatalf("err = %v", err)
	}
}

func TestCompleteAnsweredPostsResult(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "42", nil); err != nil {
		t.Fatal(err)
	}
	r := f.s.runs[f.run.ID]
	if r.State != router.StateSucceeded || r.Result != "42" || r.SessionID != "sess-1" {
		t.Errorf("run = %+v", r)
	}
	if len(f.rep.milestones) != 1 || f.rep.milestones[0] != "result: 42" {
		t.Errorf("milestones = %v", f.rep.milestones)
	}
	if len(f.followed) != 1 || f.followed[0] != f.run.ConversationID {
		t.Errorf("followed = %v", f.followed)
	}
}

func TestPullRequestBodyHasRunIDNotLink(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "done it", map[string]string{"soemii/b": branch, "soemii/a": branch})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.host.prs) != 2 {
		t.Fatalf("prs = %v", f.host.prs)
	}
	pr := f.host.prs[0]
	if pr.Repo != "soemii/a" || pr.Head != branch || pr.Base != "main" || pr.Title != "ORC-12: Fix it" ||
		!strings.Contains(pr.Body, "done it") || !strings.HasSuffix(pr.Body, "\n\nRun-ID: `"+f.run.ID.String()+"`") || strings.Contains(pr.Body, "/runs/") {
		t.Errorf("pr = %v", pr)
	}
	if f.host.prs[1].Base != "develop" {
		t.Errorf("base = %s", f.host.prs[1].Base)
	}
	r := f.s.runs[f.run.ID]
	if r.State != router.StateSucceeded || len(r.PRURLs) != 2 {
		t.Errorf("run = %+v", r)
	}
	want := "result: Fertig. Pull Request: https://gh/soemii/a/pull/1\nhttps://gh/soemii/b/pull/1"
	if len(f.rep.milestones) != 1 || f.rep.milestones[0] != want {
		t.Errorf("milestones = %q", f.rep.milestones)
	}
	if len(f.followed) != 1 {
		t.Errorf("followed = %v", f.followed)
	}
}

func TestCompletePRFailureMarksFailed(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.host.prErr = errors.New("422 boom")
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", map[string]string{"soemii/a": branch}); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateFailed {
		t.Errorf("state = %s", f.state())
	}
	if len(f.rep.milestones) != 1 || !strings.HasPrefix(f.rep.milestones[0], "result: Abgebrochen: ") || !strings.Contains(f.rep.milestones[0], "422 boom") {
		t.Errorf("milestones = %v", f.rep.milestones)
	}
	if len(f.followed) != 1 {
		t.Errorf("followed = %v", f.followed)
	}
}

func TestCompleteFailedReportsReason(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_FAILED, "timeout", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateFailed || f.rep.milestones[0] != "result: Abgebrochen: timeout" {
		t.Errorf("state=%s milestones=%v", f.state(), f.rep.milestones)
	}
}

func TestCompleteWaitingDoesNotStartFollowUp(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_WAITING, "which branch?", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateWaitingForInput || f.rep.milestones[0] != "question: which branch?" || len(f.followed) != 0 {
		t.Errorf("state=%s milestones=%v followed=%v", f.state(), f.rep.milestones, f.followed)
	}
}

func TestCompleteAnsweredStartsFollowUp(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	_ = f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "a", nil)
	if len(f.followed) != 1 {
		t.Errorf("followed = %v", f.followed)
	}
}

func TestCompleteFollowUpErrorIsNotReturned(t *testing.T) {
	f := newFixture(t, "question")
	f.o.followUp = func(context.Context, uuid.UUID) error { return errors.New("boom") }
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "a", nil); err != nil {
		t.Fatal(err)
	}
}

func TestCompleteStoreFailureSkipsMilestone(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	f.s.failUpdate = true
	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "a", nil); err == nil {
		t.Fatal("want error")
	}
	if len(f.rep.milestones) != 0 || len(f.followed) != 0 {
		t.Error("side effects after failed update")
	}
}

func TestRecordEventRedactsSecrets(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	secret := "ghp_" + strings.Repeat("a", 36)
	ev := &pluginv1.AgentEvent{Type: "message", Text: "token " + secret}
	if err := f.o.RecordEvent(context.Background(), "w1", f.run.ID, ev); err != nil {
		t.Fatal(err)
	}
	last := f.s.events[len(f.s.events)-1]
	raw, ok := last.payload.(json.RawMessage)
	if !ok || last.typ != "message" {
		t.Fatalf("event = %+v", last)
	}
	if strings.Contains(string(raw), secret) || !strings.Contains(string(raw), "token ****") {
		t.Errorf("payload = %s", raw)
	}
}

func TestRecordEventForeignWorkerDenied(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	n := len(f.s.events)
	err := f.o.RecordEvent(context.Background(), "x", f.run.ID, &pluginv1.AgentEvent{Type: "message"})
	if !errors.Is(err, ErrNotLeaseOwner) || len(f.s.events) != n {
		t.Fatalf("err = %v", err)
	}
}

func tokenText() (string, string) {
	secret := "ghp_" + strings.Repeat("d", 36)
	return secret, "see " + secret
}

func TestCompletePushedRedactsResultAndPRBody(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	secret, text := tokenText()
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, text, map[string]string{"soemii/a": branch}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.host.prs[0].Body, secret) || !strings.Contains(f.host.prs[0].Body, "see ****") {
		t.Errorf("body = %s", f.host.prs[0].Body)
	}
	if got := f.s.runs[f.run.ID].Result; got != "see ****" {
		t.Errorf("result = %q", got)
	}
}

func TestCompleteFailedRedactsResult(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	secret, text := tokenText()
	_ = f.complete("w1", workerv1.CompleteRunRequest_FAILED, text, nil)
	if got := f.s.runs[f.run.ID].Result; strings.Contains(got, secret) || got != "see ****" {
		t.Errorf("result = %q", got)
	}
	if strings.Contains(f.rep.milestones[0], secret) {
		t.Errorf("milestone = %q", f.rep.milestones[0])
	}
}

func assertUnchanged(t *testing.T, f *fixture) {
	t.Helper()
	if len(f.host.prs) != 0 || f.state() != router.StateRunning || len(f.rep.milestones) != 0 || len(f.followed) != 0 {
		t.Errorf("run changed: prs=%d state=%s", len(f.host.prs), f.state())
	}
}

func TestCompletePushedOnQuestionDenied(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", map[string]string{"soemii/a": branch})
	if !errors.Is(err, ErrWriteNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, f)
}

func TestCompletePushedForeignBranchRejected(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", map[string]string{"soemii/a": "main"})
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, f)
}

func TestCompletePushedWithoutBranchesRejected(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", nil); !errors.Is(err, ErrInvalidOutcome) {
		t.Fatalf("err = %v", err)
	}
	assertUnchanged(t, f)
}

func TestCompleteTwiceOpensPROnce(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	b := map[string]string{"soemii/a": branch}
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", b); err != nil {
		t.Fatal(err)
	}
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", b); !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("err = %v", err)
	}
	if len(f.host.prs) != 1 {
		t.Errorf("prs = %d", len(f.host.prs))
	}
}

func TestCompletePartialPRFailureKeepsOpenedURLs(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.host.failRepo = "soemii/b"
	err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "x", map[string]string{"soemii/a": branch, "soemii/b": branch})
	if err != nil {
		t.Fatal(err)
	}
	r := f.s.runs[f.run.ID]
	if r.State != router.StateFailed || len(r.PRURLs) != 1 || r.PRURLs[0] != "https://gh/soemii/a/pull/1" {
		t.Errorf("run = %+v", r)
	}
	if !strings.Contains(f.rep.milestones[0], "https://gh/soemii/a/pull/1") {
		t.Errorf("milestone = %q", f.rep.milestones[0])
	}
}

func TestRecordEventRejectsUnknownType(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	n := len(f.s.events)
	err := f.o.RecordEvent(context.Background(), "w1", f.run.ID, &pluginv1.AgentEvent{Type: "evil"})
	if !errors.Is(err, ErrInvalidEvent) || len(f.s.events) != n {
		t.Fatalf("err = %v", err)
	}
}

func TestCompleteAnsweredEmptyTextPostsFallback(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "  ", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateSucceeded || len(f.rep.milestones) != 1 || f.rep.milestones[0] != "result: "+textNoAnswer {
		t.Errorf("state=%s milestones=%v", f.state(), f.rep.milestones)
	}
}

func TestCompleteWaitingStoresRedactedQuestionAsAgentInput(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	_, text := tokenText()
	if err := f.complete("w1", workerv1.CompleteRunRequest_WAITING, text, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.s.inputs) != 1 {
		t.Fatalf("inputs = %+v", f.s.inputs)
	}
	in := f.s.inputs[0]
	if !in.FromAgent || in.ActorEmail != "" || in.Body != "see ****" || in.RunID == nil || *in.RunID != f.run.ID ||
		in.ConversationID != f.run.ConversationID || in.Tenant != "acme" || !in.CreatedAt.Equal(f.now) || in.ID == uuid.Nil {
		t.Errorf("input = %+v", in)
	}
}

func TestCompleteAnsweredStoresNoAgentInput(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	_ = f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "42", nil)
	if len(f.s.inputs) != 0 {
		t.Errorf("inputs = %+v", f.s.inputs)
	}
}

func withTracker(f *fixture, tr fakeTracker) { f.o.tracker = tr }

func TestStatusSetOnLeaseAndSuccess(t *testing.T) {
	f := newFixture(t, "task")
	var got []string
	withTracker(f, fakeTracker{statuses: &got})
	f.lease(t)
	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "done", map[string]string{"soemii/a": branch, "soemii/b": branch}); err != nil {
		t.Fatal(err)
	}
	if want := "In Progress,In Review"; strings.Join(got, ",") != want { // pushing is unmapped
		t.Fatalf("statuses = %v, want %s", got, want)
	}
}

func TestStatusNotSetForQuestionRuns(t *testing.T) {
	f := newFixture(t, "question")
	var got []string
	withTracker(f, fakeTracker{statuses: &got})
	f.lease(t)
	if len(got) != 0 {
		t.Fatalf("statuses = %v, want none", got)
	}
}

func TestStatusFailureRecordedAndRunContinues(t *testing.T) {
	f := newFixture(t, "task")
	withTracker(f, fakeTracker{err: errors.New("jira 500")})
	f.lease(t)
	if f.state() != router.StateRunning {
		t.Fatalf("state = %s", f.state())
	}
	last := f.s.events[len(f.s.events)-1]
	if want := "status_failed"; last.typ != want {
		t.Fatalf("last event = %v", last)
	}
	if p := last.payload.(map[string]string); p["state"] != "running" || p["status"] != "In Progress" || p["error"] != "jira 500" {
		t.Fatalf("payload = %v", p)
	}
}

func credentialsThenComplete(t *testing.T, outcome workerv1.CompleteRunRequest_Outcome) *fixture {
	t.Helper()
	f := newFixture(t, "question")
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := f.complete("w1", outcome, "x", nil); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCredentialsRevokedAfterComplete(t *testing.T) {
	succeeded := credentialsThenComplete(t, workerv1.CompleteRunRequest_ANSWERED)
	failed := credentialsThenComplete(t, workerv1.CompleteRunRequest_FAILED)

	if succeeded.state() != router.StateSucceeded || strings.Join(succeeded.host.revoked, ",") != "c1" {
		t.Errorf("succeeded: state=%s revoked=%v, want c1", succeeded.state(), succeeded.host.revoked)
	}
	if failed.state() != router.StateFailed || strings.Join(failed.host.revoked, ",") != "c1" {
		t.Errorf("failed: state=%s revoked=%v, want c1", failed.state(), failed.host.revoked)
	}
	if succeeded.host.unbounded+failed.host.unbounded != 0 {
		t.Errorf("revoke calls without deadline: %d", succeeded.host.unbounded+failed.host.unbounded)
	}
}

func TestRevokeRunsOutsideCompletionLock(t *testing.T) {
	f := newFixture(t, "question")
	f.host.heldLock = func() bool {
		if f.o.completeMu.TryLock() {
			f.o.completeMu.Unlock()
			return false
		}
		return true
	}
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, false); err != nil {
		t.Fatal(err)
	}

	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "x", nil); err != nil {
		t.Fatal(err)
	}

	if len(f.host.revoked) != 1 || f.host.underLock != 0 {
		t.Fatalf("revoked = %v, under lock = %d", f.host.revoked, f.host.underLock)
	}
}

func TestCredentialsIssuedEventHoldsOnlyID(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, false); err != nil {
		t.Fatal(err)
	}
	last := f.s.events[len(f.s.events)-1]
	if got, ok := last.payload.(map[string]string); last.typ != eventCredentialsIssued || !ok ||
		len(got) != 1 || got["credential_id"] != "c1" {
		t.Fatalf("event = %+v", last)
	}
}

func TestCredentialsNotRevokedWhileWaiting(t *testing.T) {
	f := credentialsThenComplete(t, workerv1.CompleteRunRequest_WAITING)
	if len(f.host.revoked) != 0 {
		t.Fatalf("revoked = %v, want none while waiting", f.host.revoked)
	}
}

func (f *fixture) requestCancel() { f.s.runs[f.run.ID].CancelRequested = true }

func (f *fixture) lateNotice() string {
	return "Abbruch kam zu spät: Der Run war schon fertig.\n\nRun-ID: `" + f.run.ID.String() + "`"
}

func (f *fixture) cancelledNotice() string {
	return "Run abgebrochen.\n\nRun-ID: `" + f.run.ID.String() + "`"
}

// A cancel that arrives after the worker pushed loses: the run finishes and
// the ticket is told the cancel came too late.
func TestCancelAfterPushFinishesRunWithLateNotice(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()

	if err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "done", map[string]string{"soemii/a": branch}); err != nil {
		t.Fatal(err)
	}
	if len(f.host.prs) != 1 || f.host.prs[0].Repo != "soemii/a" {
		t.Errorf("pull requests = %v", f.host.prs)
	}
	if f.state() != router.StateSucceeded || len(f.rep.milestones) != 1 {
		t.Errorf("state = %s milestones = %v", f.state(), f.rep.milestones)
	}
	if strings.Join(f.rep.notices, "|") != f.lateNotice() {
		t.Errorf("notices = %q", f.rep.notices)
	}
}

func TestCancelBeforeAnswerDeliversAnswerWithLateNotice(t *testing.T) {
	f := newFixture(t, "question")
	f.lease(t)
	f.requestCancel()

	if err := f.complete("w1", workerv1.CompleteRunRequest_ANSWERED, "42", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateSucceeded || len(f.rep.milestones) != 1 {
		t.Errorf("state = %s milestones = %v", f.state(), f.rep.milestones)
	}
	if strings.Join(f.rep.notices, "|") != f.lateNotice() {
		t.Errorf("notices = %q", f.rep.notices)
	}
}

func TestFailedOutcomeOfCancelRequestedRunEndsCancelled(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()

	if err := f.complete("w1", workerv1.CompleteRunRequest_FAILED, "stopped", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateCancelled || len(f.rep.milestones) != 0 {
		t.Errorf("state = %s milestones = %v", f.state(), f.rep.milestones)
	}
	if strings.Join(f.rep.notices, "|") != f.cancelledNotice() {
		t.Errorf("notices = %q", f.rep.notices)
	}
}

func TestCompleteOfCancelRequestedRunRevokesCredentials(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, true); err != nil {
		t.Fatal(err)
	}
	f.requestCancel()

	if err := f.complete("w1", workerv1.CompleteRunRequest_FAILED, "context canceled", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.host.revoked, ",") != "c1" || f.host.unbounded != 0 {
		t.Fatalf("revoked = %v, unbounded = %d", f.host.revoked, f.host.unbounded)
	}
}

func TestCredentialsOfCancelRequestedRunRefused(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()

	if _, err := f.o.Credentials(context.Background(), "w1", f.run.ID, true); !errors.Is(err, ErrCancelRequested) {
		t.Fatalf("err = %v", err)
	}
	if f.host.credCalls != 0 {
		t.Errorf("credentials issued %d times", f.host.credCalls)
	}
}

func TestLeaseExpiryOfCancelRequestedRunCancels(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()
	f.now = f.now.Add(time.Hour) // lease was 25 minutes

	if a, err := f.o.Lease(context.Background(), "w2"); a != nil || err != nil {
		t.Fatalf("Lease = %v, %v", a, err)
	}
	if f.state() != router.StateCancelled {
		t.Fatalf("state = %s", f.state())
	}
	if strings.Join(f.rep.notices, "|") != f.cancelledNotice() {
		t.Errorf("notices = %q", f.rep.notices)
	}
}

func TestCancelWhilePushingStillOpensAllPullRequests(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.host.onPR = f.requestCancel // the cancel lands while the first pull request is being opened

	err := f.complete("w1", workerv1.CompleteRunRequest_PUSHED, "done", map[string]string{"soemii/a": branch, "soemii/b": branch})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.host.prs) != 2 {
		t.Errorf("pull requests = %v, want both", f.host.prs)
	}
	if f.state() != router.StateSucceeded {
		t.Errorf("state = %s", f.state())
	}
}

func TestCancelRacingWaitingCompletionEndsCancelled(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.s.onAddInput = f.requestCancel // after transition read the run, before the outcome is written

	if err := f.complete("w1", workerv1.CompleteRunRequest_WAITING, "Welche Datei?", nil); err != nil {
		t.Fatal(err)
	}
	if f.state() != router.StateCancelled || len(f.rep.milestones) != 0 {
		t.Errorf("state = %s milestones = %v", f.state(), f.rep.milestones)
	}
	if strings.Join(f.rep.notices, "|") != f.cancelledNotice() {
		t.Errorf("notices = %q", f.rep.notices)
	}
}

func TestLeaseSweepThenLateCompleteNoticesOnce(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()
	f.now = f.now.Add(time.Hour)
	if _, err := f.o.Lease(context.Background(), "w2"); err != nil {
		t.Fatal(err)
	}

	err := f.complete("w1", workerv1.CompleteRunRequest_FAILED, "context canceled", nil)
	if !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("late complete = %v", err)
	}
	if strings.Join(f.rep.notices, "|") != f.cancelledNotice() {
		t.Errorf("notices = %q, want exactly one", f.rep.notices)
	}
}

func TestCancelFlaggedOnlyOnceWins(t *testing.T) {
	f := newFixture(t, "task")
	f.lease(t)
	f.requestCancel()

	first, err := f.o.cancelFlagged(context.Background(), f.run.ID)
	if err != nil || first.State != router.StateCancelled {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if _, err := f.o.cancelFlagged(context.Background(), f.run.ID); !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("second = %v", err)
	}
}

type fakeCatalog map[string]catalog.Entry

func (c fakeCatalog) Lookup(id string) (catalog.Entry, bool) { e, ok := c[id]; return e, ok }

var javaCatalog = fakeCatalog{"java21-maven3": {ID: "java21-maven3", Image: "ghcr.io/orchivio/java21-maven3:1",
	Egress: []string{"repo.maven.apache.org:443"}}}

func leaseOrFail(t *testing.T, f *fixture) *workerv1.RunAssignment {
	t.Helper()
	a, err := f.o.Lease(context.Background(), "w1")
	if err != nil || a == nil {
		t.Fatalf("Lease = %v, %v", a, err)
	}
	return a
}

func TestLeaseResolvesCatalogEntry(t *testing.T) {
	f := newProjectFixture(t, "task", func(p *config.Project) {
		p.Sandbox = config.Sandbox{CatalogEntry: "java21-maven3"}
		p.Egress = []string{"nexus:443", "repo.maven.apache.org:443"}
	})
	f.o.UseCatalog(javaCatalog)
	a := leaseOrFail(t, f)
	if a.SandboxImage != "ghcr.io/orchivio/java21-maven3:1" {
		t.Errorf("image = %q", a.SandboxImage)
	}
	if got := strings.Join(a.Egress, ","); got != "repo.maven.apache.org:443,nexus:443" {
		t.Errorf("egress = %s", got)
	}
}

func TestLeaseUsesCustomImage(t *testing.T) {
	f := newProjectFixture(t, "task", func(p *config.Project) {
		p.Sandbox = config.Sandbox{Image: "registry.example/custom:2"}
		p.Egress = []string{"nexus:443"}
	})
	f.o.UseCatalog(javaCatalog)
	a := leaseOrFail(t, f)
	if a.SandboxImage != "registry.example/custom:2" || strings.Join(a.Egress, ",") != "nexus:443" {
		t.Errorf("image = %q, egress = %v", a.SandboxImage, a.Egress)
	}
}

func TestLeaseWithoutSandboxLeavesImageEmpty(t *testing.T) {
	f := newFixture(t, "task")
	a := leaseOrFail(t, f)
	if a.SandboxImage != "" || len(a.Egress) != 0 || len(a.Routes) != 0 {
		t.Errorf("image = %q, egress = %v, routes = %v", a.SandboxImage, a.Egress, a.Routes)
	}
}

func routeProject(p *config.Project) {
	p.Routes = []config.Route{
		{Name: "nexus", URL: "https://nexus.example/repo", Auth: &config.RouteAuth{Type: "basic", Username: "ci", Secret: "s3cret"}},
		{Name: "public", URL: "https://public.example"},
	}
}

func TestLeaseRoutesCarryNoSecret(t *testing.T) {
	f := newProjectFixture(t, "task", routeProject)
	a := leaseOrFail(t, f)
	if len(a.Routes) != 2 || !a.Routes[0].HasAuth || a.Routes[1].HasAuth || a.Routes[0].Url != "https://nexus.example/repo" {
		t.Fatalf("routes = %v", a.Routes)
	}
	raw, err := protojson.Marshal(a)
	if err != nil || strings.Contains(string(raw), "s3cret") {
		t.Errorf("assignment leaks secret: %s, %v", raw, err)
	}
}

func TestLeaseFailsRunWhenCatalogEntryGone(t *testing.T) {
	f := newProjectFixture(t, "task", func(p *config.Project) { p.Sandbox = config.Sandbox{CatalogEntry: "gone"} })
	f.o.UseCatalog(javaCatalog)
	a, err := f.o.Lease(context.Background(), "w1")
	if err != nil || a != nil {
		t.Fatalf("Lease = %v, %v", a, err)
	}
	if f.state() != router.StateFailed || !strings.Contains(f.s.runs[f.run.ID].Result, "no longer exists") {
		t.Errorf("state = %s, result = %q", f.state(), f.s.runs[f.run.ID].Result)
	}
}

// cancellingCatalog knows no entry and cancels the lease poll while
// answering, like a worker hanging up mid-poll.
type cancellingCatalog struct{ cancel context.CancelFunc }

func (c cancellingCatalog) Lookup(string) (catalog.Entry, bool) {
	c.cancel()
	return catalog.Entry{}, false
}

func TestLeaseFailsGoneEntryRunEvenWhenPollEnds(t *testing.T) {
	f := newProjectFixture(t, "task", func(p *config.Project) { p.Sandbox = config.Sandbox{CatalogEntry: "gone"} })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.o.UseCatalog(cancellingCatalog{cancel})
	f.o.Lease(ctx, "w1")
	if f.state() != router.StateFailed {
		t.Errorf("state = %s, want failed", f.state())
	}
}

func TestRouteCredentialsOnlyForLeaseOwner(t *testing.T) {
	f := newProjectFixture(t, "task", routeProject)
	f.lease(t)
	if _, err := f.o.RouteCredentials(context.Background(), "intruder", f.run.ID); !errors.Is(err, ErrNotLeaseOwner) {
		t.Fatalf("foreign worker err = %v", err)
	}
	creds, err := f.o.RouteCredentials(context.Background(), "w1", f.run.ID)
	if err != nil || len(creds) != 1 {
		t.Fatalf("RouteCredentials = %v, %v", creds, err)
	}
	if c := creds[0]; c.Name != "nexus" || c.Secret != "s3cret" || c.Type != "basic" || c.Username != "ci" {
		t.Errorf("credential = %v", c)
	}
	for _, e := range f.s.events {
		if strings.Contains(string(mustJSON(t, e.payload)), "s3cret") {
			t.Errorf("event %s leaks secret", e.typ)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
