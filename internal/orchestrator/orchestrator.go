// Package orchestrator is the server side of the run lifecycle: workers
// lease runs, stream events, fetch repo credentials and complete runs.
package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/contract/redact"
	"github.com/orchivio/orchestrator/internal/catalog"
	"github.com/orchivio/orchestrator/internal/config"
	"github.com/orchivio/orchestrator/internal/router"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	workerv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/worker/v1"
)

var (
	// ErrNotLeaseOwner is returned when the worker does not hold the run's lease.
	ErrNotLeaseOwner = errors.New("worker does not own the lease of this run")
	// ErrWriteNotAllowed is returned for write credentials on non-task runs.
	ErrWriteNotAllowed = errors.New("write credentials are only issued for task runs")
	// ErrInvalidOutcome is returned for an unspecified or unknown outcome.
	ErrInvalidOutcome = errors.New("invalid run outcome")
	// ErrUnknownRun is returned when the run id does not exist.
	ErrUnknownRun = errors.New("unknown run")
	// ErrBranchMismatch is returned when a pushed branch is not the run's branch.
	ErrBranchMismatch = errors.New("pushed branch does not match the run branch")
	// ErrInvalidEvent is returned for event types outside the normalized set.
	ErrInvalidEvent = errors.New("invalid event type")
	// ErrCancelRequested is returned to the worker of a run that is to stop.
	ErrCancelRequested = errors.New("run is cancelled, stop it")
	// errCancelledMeanwhile aborts a completion that a cancel request overtook.
	errCancelledMeanwhile = errors.New("run was cancelled meanwhile")
)

const (
	leaseGrace             = 5 * time.Minute
	completeTimeout        = 30 * time.Second
	eventRunState          = "run.state"
	eventCredentialsIssued = "credentials_issued"
	kindTask               = "task"
	milestoneQuestion      = config.MilestoneQuestion
	milestoneResult        = config.MilestoneResult
	abortedPrefix          = "Abgebrochen: "
	donePrefix             = "Fertig. Pull Request: "
	textNoAnswer           = "Der Agent hat keine Antwort geliefert."
	redactedFallbackFmt    = `{"type":%q,"redacted":true}`
)

var eventTypes = []string{"run.started", "tool.called", "tool.finished", "file.changed", "message",
	"question.asked", "usage", "run.finished"}

// Orchestrator implements the worker-facing run lifecycle.
type Orchestrator struct {
	cfg      *config.Sync
	store    Store
	codeHost CodeHost
	tracker  router.Tracker
	reporter router.Reporter
	followUp func(ctx context.Context, conversationID uuid.UUID) error
	now      func() time.Time
	leaseFor time.Duration
	catalog  Catalog // nil: no catalog entry is known
	// ponytail: global lock, conditional UPDATE ... WHERE state='running' if more than one server process
	completeMu sync.Mutex
}

// Catalog finds a sandbox catalog entry by id.
type Catalog interface {
	Lookup(id string) (catalog.Entry, bool)
}

// UseCatalog sets the catalog that project catalog entries resolve against.
// Call it before serving.
func (o *Orchestrator) UseCatalog(c Catalog) { o.catalog = c }

// New wires the orchestrator. leaseFor is the lease length used when the
// run's profile is unknown.
func New(cfg *config.Sync, s Store, ch CodeHost, tracker router.Tracker, rep router.Reporter,
	followUp func(ctx context.Context, conversationID uuid.UUID) error, now func() time.Time,
	leaseFor time.Duration) *Orchestrator {
	return &Orchestrator{cfg: cfg, store: s, codeHost: ch, tracker: tracker, reporter: rep,
		followUp: followUp, now: now, leaseFor: leaseFor}
}

// Lease hands the next queued run to the worker; nil when the queue is empty.
// It first cancels flagged runs whose worker let the lease run out. A run whose
// sandbox catalog entry no longer exists is failed at once and nil returned.
func (o *Orchestrator) Lease(ctx context.Context, workerID string) (*workerv1.RunAssignment, error) {
	o.cancelExpired(ctx)
	run, err := o.store.LeaseNext(ctx, workerID, o.now().Add(o.leaseFor))
	if err != nil || run == nil {
		return nil, err
	}
	profile, hasProfile := o.profile(run)
	if err := o.extendLease(ctx, run, profile, hasProfile); err != nil {
		return nil, err
	}
	o.recordState(ctx, run)
	a := &workerv1.RunAssignment{
		RunId: run.ID.String(), Tenant: run.Tenant, Kind: run.Kind, Branch: run.Branch,
		TicketRef: run.TicketRef, TicketTitle: o.ticketTitle(ctx, run),
		Spec: &pluginv1.RunSpec{RunId: run.ID.String(), Prompt: run.Prompt, Model: profile.Model, Instructions: profile.Instructions},
	}
	if run.LeaseUntil != nil {
		a.LeaseUntil = timestamppb.New(*run.LeaseUntil)
	}
	if hasProfile {
		a.MaxDuration = durationpb.New(profile.MaxDuration)
	}
	if _, project, found := o.cfg.Current().ProjectFor(run.Tenant, run.Project); found {
		return o.withProject(ctx, workerID, run, project, a)
	}
	return a, nil
}

// extendLease stretches the lease to the profile's max duration plus grace.
func (o *Orchestrator) extendLease(ctx context.Context, run *router.Run, profile config.Profile, hasProfile bool) error {
	if !hasProfile {
		return nil
	}
	until := o.now().Add(profile.MaxDuration + leaseGrace)
	run.LeaseUntil = &until
	if err := o.store.UpdateRun(ctx, *run); err != nil {
		return fmt.Errorf("extend lease of run %s: %w", run.ID, err)
	}
	return nil
}

// withProject adds the project's repos and sandbox runtime to a. When the
// project's catalog entry vanished, the run fails and nil is returned.
func (o *Orchestrator) withProject(ctx context.Context, workerID string, run *router.Run, project config.Project,
	a *workerv1.RunAssignment) (*workerv1.RunAssignment, error) {
	a.MaxDiffLines = int32(project.MaxDiffLines)
	a.Repos = assignmentRepos(run, project)
	image, egress, ok := o.sandboxRuntime(project)
	if !ok {
		// the lease poll may end now; failing the run must not be cut short, but must not hang either
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), completeTimeout)
		defer cancel()
		err := o.Complete(cctx, &workerv1.CompleteRunRequest{RunId: run.ID.String(), WorkerId: workerID,
			Outcome: workerv1.CompleteRunRequest_FAILED,
			Text:    fmt.Sprintf("catalog entry %q no longer exists", project.Sandbox.CatalogEntry)})
		return nil, err
	}
	a.SandboxImage, a.Egress, a.Routes = image, egress, assignmentRoutes(project)
	return a, nil
}

// sandboxRuntime resolves image and egress: a catalog entry's, plus the
// project's egress, or else the project's own image. ok is false when the
// catalog entry is unknown.
func (o *Orchestrator) sandboxRuntime(project config.Project) (image string, egress []string, ok bool) {
	id := project.Sandbox.CatalogEntry
	if id == "" {
		return project.Sandbox.Image, project.Egress, true
	}
	if o.catalog == nil {
		return "", nil, false
	}
	entry, found := o.catalog.Lookup(id)
	if !found {
		return "", nil, false
	}
	return entry.Image, union(entry.Egress, project.Egress), true
}

// union concatenates lists in order, keeping the first of each duplicate.
func union(lists ...[]string) []string {
	var out []string
	for _, v := range slices.Concat(lists...) {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// assignmentRoutes describes the project's routes without their secrets.
func assignmentRoutes(project config.Project) []*workerv1.Route {
	routes := make([]*workerv1.Route, 0, len(project.Routes))
	for _, r := range project.Routes {
		routes = append(routes, &workerv1.Route{Name: r.Name, Url: r.URL, HasAuth: r.Auth != nil && r.Auth.Secret != ""})
	}
	return routes
}

// assignmentRepos carries each repo's own allowed paths; an unknown slug gets none (nothing pushable).
func assignmentRepos(run *router.Run, project config.Project) []*workerv1.Repo {
	repos := make([]*workerv1.Repo, 0, len(run.Repos))
	for _, slug := range run.Repos {
		repo, _ := findRepo(project, slug)
		repos = append(repos, &workerv1.Repo{Slug: slug, BaseBranch: repo.BaseBranch, AllowedPaths: repo.AllowedPaths})
	}
	return repos
}

func findRepo(project config.Project, slug string) (config.Repo, bool) {
	for _, r := range project.Repos {
		if r.Slug == slug {
			return r, true
		}
	}
	return config.Repo{}, false
}

func (o *Orchestrator) profile(run *router.Run) (config.Profile, bool) {
	tenant, project, ok := o.cfg.Current().ProjectFor(run.Tenant, run.Project)
	if !ok {
		return config.Profile{}, false
	}
	p, ok := tenant.Profiles[project.Profile]
	return p, ok
}

// ticketTitle is best effort: a tracker outage must not block a lease or PR.
func (o *Orchestrator) ticketTitle(ctx context.Context, run *router.Run) string {
	t, err := o.tracker.GetTicket(ctx, run.Tenant, run.TicketRef)
	if err != nil || t == nil {
		slog.Warn("ticket title unavailable", "run", run.ID, "ticket", run.TicketRef, "error", err)
		return ""
	}
	return t.GetTitle()
}

// ponytail: swept on every lease poll; with no worker polling a hung worker's run stays flagged until one does
func (o *Orchestrator) cancelExpired(ctx context.Context) {
	runs, err := o.store.CancelExpired(ctx, o.now())
	if err != nil {
		slog.Error("cancel runs with expired lease failed", "error", err)
		return
	}
	// the sweep runs inside a worker's lease poll; its end must not cut the clean-up short
	finishCtx := context.WithoutCancel(ctx)
	for _, run := range runs {
		o.cancellation().Finish(finishCtx, run)
	}
}

func (o *Orchestrator) cancellation() router.Cancellation {
	return router.Cancellation{Cfg: o.cfg, Tracker: o.tracker, Store: o.store, Revoker: o.codeHost, Reporter: o.reporter}
}

// CheckRun is nil while the worker may go on with the run; ErrCancelRequested
// when it is to stop, ErrNotLeaseOwner once it lost the run.
func (o *Orchestrator) CheckRun(ctx context.Context, workerID string, runID uuid.UUID) error {
	_, err := o.active(ctx, workerID, runID)
	return err
}

// active is owned plus the cancel flag.
func (o *Orchestrator) active(ctx context.Context, workerID string, runID uuid.UUID) (*router.Run, error) {
	run, err := o.owned(ctx, workerID, runID)
	if err != nil {
		return nil, err
	}
	if run.CancelRequested {
		return nil, fmt.Errorf("run %s: %w", runID, ErrCancelRequested)
	}
	return run, nil
}

// RecordEvent stores an agent event after masking secrets.
func (o *Orchestrator) RecordEvent(ctx context.Context, workerID string, runID uuid.UUID, ev *pluginv1.AgentEvent) error {
	run, err := o.active(ctx, workerID, runID)
	if err != nil {
		return err
	}
	if !slices.Contains(eventTypes, ev.GetType()) {
		return fmt.Errorf("run %s: %w: %q", runID, ErrInvalidEvent, ev.GetType())
	}
	raw, err := protojson.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal event of run %s: %w", runID, err)
	}
	text := redact.String(string(raw))
	payload := json.RawMessage(text)
	if !json.Valid(payload) {
		payload = json.RawMessage(fmt.Sprintf(redactedFallbackFmt, ev.GetType()))
	}
	return o.store.AppendEvent(ctx, run.Tenant, run.ID, ev.GetType(), payload)
}

// Credentials issues repo credentials for the run's repos.
func (o *Orchestrator) Credentials(ctx context.Context, workerID string, runID uuid.UUID, write bool) (*pluginv1.RepoCredentials, error) {
	run, err := o.active(ctx, workerID, runID)
	if err != nil {
		return nil, err
	}
	if write && run.Kind != kindTask {
		return nil, ErrWriteNotAllowed
	}
	rc, err := o.codeHost.IssueRepoCredentials(ctx, run.Tenant, run.Repos, write)
	if err != nil || rc.GetCredentialId() == "" {
		return rc, err
	}
	// ponytail: the id lives in the run's events, no column of its own
	payload := map[string]string{"credential_id": rc.GetCredentialId()}
	if err := o.store.AppendEvent(ctx, run.Tenant, run.ID, eventCredentialsIssued, payload); err != nil {
		// Unrecorded credentials could never be revoked: withdraw them now.
		router.Revoke(ctx, o.codeHost, *run, rc.GetCredentialId())
		return nil, fmt.Errorf("record credentials of run %s: %w", run.ID, err)
	}
	return rc, nil
}

// RouteCredentials hands the secrets of the run's project routes to the
// worker holding its lease. They are neither logged nor stored as events.
func (o *Orchestrator) RouteCredentials(ctx context.Context, workerID string, runID uuid.UUID) ([]*workerv1.RouteCredential, error) {
	run, err := o.active(ctx, workerID, runID)
	if err != nil {
		return nil, err
	}
	_, project, _ := o.cfg.Current().ProjectFor(run.Tenant, run.Project)
	var creds []*workerv1.RouteCredential
	for _, r := range project.Routes {
		if r.Auth == nil || r.Auth.Secret == "" {
			continue
		}
		creds = append(creds, &workerv1.RouteCredential{Name: r.Name, Type: r.Auth.Type, Username: r.Auth.Username,
			HeaderName: r.Auth.HeaderName, Secret: r.Auth.Secret})
	}
	return creds, nil
}

// owned loads the run and checks the worker holds its lease.
func (o *Orchestrator) owned(ctx context.Context, workerID string, runID uuid.UUID) (*router.Run, error) {
	run, err := o.store.GetRun(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("get run %s: %w", runID, err)
	}
	if run == nil {
		return nil, fmt.Errorf("run %s: %w", runID, ErrUnknownRun)
	}
	if run.LeaseOwner != workerID || run.State != router.StateRunning {
		return nil, ErrNotLeaseOwner
	}
	return run, nil
}

// Complete finishes a run according to the worker's outcome. Agent text is
// redacted once here and only the redacted form is stored or forwarded.
// Credentials are revoked and the follow-up started outside the lock, so slow
// adapter calls do not hold up other runs' completion.
func (o *Orchestrator) Complete(ctx context.Context, req *workerv1.CompleteRunRequest) error {
	run, err := o.transition(ctx, req)
	if err != nil {
		return err
	}
	if run.State == router.StateCancelled {
		o.cancellation().Finish(ctx, *run) // a cancelled conversation starts no follow-up
		return nil
	}
	o.noticeLateCancel(ctx, run)
	if run.State != router.StateWaitingForInput {
		// ponytail: a waiting run keeps its credentials until it finishes or they expire
		router.RevokeIssued(ctx, o.store, o.codeHost, *run)
		if err := o.followUp(ctx, run.ConversationID); err != nil {
			slog.Error("follow-up after run failed", "run", run.ID, "error", err)
		}
	}
	return nil
}

// transition moves the run to the state the worker's outcome calls for.
func (o *Orchestrator) transition(ctx context.Context, req *workerv1.CompleteRunRequest) (*router.Run, error) {
	o.completeMu.Lock()
	defer o.completeMu.Unlock()
	runID, err := uuid.Parse(req.GetRunId())
	if err != nil {
		return nil, fmt.Errorf("run id %q: %w", req.GetRunId(), err)
	}
	run, err := o.owned(ctx, req.GetWorkerId(), runID)
	if err != nil {
		return nil, err
	}
	run.SessionID = req.GetSessionId()
	// A finished run (pushed or answered) wins over a cancel request; a run
	// that is waiting or failed ends as cancelled.
	wins := req.GetOutcome() == workerv1.CompleteRunRequest_PUSHED || req.GetOutcome() == workerv1.CompleteRunRequest_ANSWERED
	if run.CancelRequested && !wins {
		return o.cancelFlagged(ctx, run.ID)
	}
	text := redact.String(req.GetText())
	switch req.GetOutcome() {
	case workerv1.CompleteRunRequest_ANSWERED:
		answer := text
		if strings.TrimSpace(answer) == "" {
			answer = textNoAnswer
		}
		err = o.finish(ctx, run, true, router.StateSucceeded, text, milestoneResult, answer)
	case workerv1.CompleteRunRequest_PUSHED:
		if err = validatePushed(run, req); err == nil {
			err = o.completePushed(ctx, run, req.GetPushedBranches(), text)
		}
	case workerv1.CompleteRunRequest_WAITING:
		if err = o.addQuestion(ctx, run, text); err == nil {
			err = o.finish(ctx, run, false, router.StateWaitingForInput, text, milestoneQuestion, text)
		}
	case workerv1.CompleteRunRequest_FAILED:
		err = o.finish(ctx, run, false, router.StateFailed, text, milestoneResult, abortedPrefix+text)
	default:
		return nil, fmt.Errorf("run %s: %w: %v", runID, ErrInvalidOutcome, req.GetOutcome())
	}
	if errors.Is(err, errCancelledMeanwhile) {
		return o.cancelFlagged(ctx, run.ID)
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// cancelFlagged ends the flagged run as cancelled; the caller finishes it. Lost
// against the lease sweep, the run is no longer the worker's.
func (o *Orchestrator) cancelFlagged(ctx context.Context, runID uuid.UUID) (*router.Run, error) {
	run, err := o.store.CancelFlagged(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("cancel run %s: %w", runID, err)
	}
	if run == nil {
		return nil, ErrNotLeaseOwner
	}
	return run, nil
}

// addQuestion keeps the agent's question as a history row of its own, so the
// resumed run sees it before the human answer.
func (o *Orchestrator) addQuestion(ctx context.Context, run *router.Run, text string) error {
	runID := run.ID
	in := router.Input{ID: uuid.New(), Tenant: run.Tenant, ConversationID: run.ConversationID, Body: text,
		RunID: &runID, CreatedAt: o.now(), FromAgent: true}
	if err := o.store.AddInput(ctx, in); err != nil {
		return fmt.Errorf("store question of run %s: %w", run.ID, err)
	}
	return nil
}

func validatePushed(run *router.Run, req *workerv1.CompleteRunRequest) error {
	if run.Kind != kindTask {
		return ErrWriteNotAllowed
	}
	if len(req.GetPushedBranches()) == 0 {
		return fmt.Errorf("run %s: %w: PUSHED without branches", run.ID, ErrInvalidOutcome)
	}
	for slug, branch := range req.GetPushedBranches() {
		if branch != run.Branch {
			return fmt.Errorf("run %s repo %s: %w", run.ID, slug, ErrBranchMismatch)
		}
	}
	return nil
}

func (o *Orchestrator) completePushed(ctx context.Context, run *router.Run, branches map[string]string, text string) error {
	run.State = router.StatePushing
	run.Result = text
	if err := o.update(ctx, run, true); err != nil {
		return err
	}
	o.recordState(ctx, run)
	urls, err := o.openPullRequests(ctx, run, branches, text)
	run.PRURLs = urls
	if err != nil {
		reason := redact.String(err.Error())
		if len(urls) > 0 {
			reason += "\nBereits geöffnet: " + strings.Join(urls, "\n")
		}
		return o.finish(ctx, run, true, router.StateFailed, reason, milestoneResult, abortedPrefix+reason)
	}
	return o.finish(ctx, run, true, router.StateSucceeded, text, milestoneResult, donePrefix+strings.Join(urls, "\n"))
}

func (o *Orchestrator) openPullRequests(ctx context.Context, run *router.Run, branches map[string]string, text string) ([]string, error) {
	_, project, _ := o.cfg.Current().ProjectFor(run.Tenant, run.Project)
	title := run.TicketRef + ": " + o.ticketTitle(ctx, run)
	body := text + router.RunIDSuffix(run.ID)
	slugs := make([]string, 0, len(branches))
	for slug := range branches {
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)
	var urls []string
	for _, slug := range slugs {
		repo, ok := findRepo(project, slug)
		if !ok {
			return urls, fmt.Errorf("repo %s is not configured for project %s", slug, run.Project)
		}
		pr, err := o.codeHost.OpenPullRequest(ctx, run.Tenant, &pluginv1.OpenPullRequestRequest{
			Repo: slug, Base: repo.BaseBranch, Head: branches[slug], Title: title, Body: body})
		if err != nil {
			return urls, fmt.Errorf("open pull request in %s: %w", slug, err)
		}
		urls = append(urls, pr.GetUrl())
	}
	return urls, nil
}

// finish persists the final state, then reports the milestone. A failing
// milestone is logged only: the state is already durable.
func (o *Orchestrator) finish(ctx context.Context, run *router.Run, wins bool, state, result, milestone, text string) error {
	run.State = state
	run.Result = result
	if err := o.update(ctx, run, wins); err != nil {
		return err
	}
	o.recordState(ctx, run)
	if err := o.reporter.Milestone(ctx, *run, milestone, text); err != nil {
		slog.Error("milestone failed", "run", run.ID, "milestone", milestone, "error", err)
	}
	return nil
}

// update writes the worker's outcome. Unless wins, it loses against a cancel
// request that came first (errCancelledMeanwhile).
func (o *Orchestrator) update(ctx context.Context, run *router.Run, wins bool) error {
	if wins {
		if err := o.store.UpdateRun(ctx, *run); err != nil {
			return fmt.Errorf("update run %s: %w", run.ID, err)
		}
		return nil
	}
	ok, err := o.store.UpdateRunUnlessCancelled(ctx, *run)
	if err != nil {
		return fmt.Errorf("update run %s: %w", run.ID, err)
	}
	if !ok {
		return errCancelledMeanwhile
	}
	return nil
}

// noticeLateCancel tells the ticket that a cancel request came after the run
// had already finished.
func (o *Orchestrator) noticeLateCancel(ctx context.Context, run *router.Run) {
	fresh, err := o.store.GetRun(ctx, run.ID)
	if err != nil || fresh == nil || !fresh.CancelRequested {
		return
	}
	if err := o.reporter.Notice(ctx, run.Tenant, run.TicketRef, router.TextCancelTooLate+router.RunIDSuffix(run.ID)); err != nil {
		slog.Warn("late cancel notice not posted", "run", run.ID, "ticket", run.TicketRef, "err", err)
	}
}

func (o *Orchestrator) recordState(ctx context.Context, run *router.Run) {
	if err := o.store.AppendEvent(ctx, run.Tenant, run.ID, eventRunState, map[string]string{"state": run.State}); err != nil {
		slog.Error("record state event failed", "run", run.ID, "error", err)
	}
	router.ApplyStatus(ctx, o.cfg, o.tracker, o.store, *run, run.State)
}
