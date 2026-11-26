package router

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/classifier"
	"github.com/orchivio/orchestrator/internal/config"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
)

const (
	actor = "you@example.com"
	asker = "asker@example.com" // questions role only
)

type fakeStore struct {
	seen   map[string]bool
	convs  []*Conversation
	inputs []*Input
	runs   []*Run
	events []string
	issued []string // credential ids returned by IssuedCredentialIDs

	markErr, addErr error
}

func (s *fakeStore) CancelRun(_ context.Context, id uuid.UUID) (*Run, error) {
	for _, r := range s.runs {
		if r.ID != id {
			continue
		}
		switch r.State {
		case StateRunning, StatePushing:
			r.CancelRequested = true
		case StateClassifying, StateQueued, StateWaitingForInput:
			r.State = StateCancelled
		default:
			return nil, nil
		}
		cp := *r
		return &cp, nil
	}
	return nil, nil
}
func (s *fakeStore) IssuedCredentialIDs(context.Context, uuid.UUID) ([]string, error) {
	return s.issued, nil
}

func (s *fakeStore) MarkInbound(_ context.Context, tenant, source, id string) (bool, error) {
	if s.markErr != nil {
		return false, s.markErr
	}
	k := tenant + "/" + source + "/" + id
	if s.seen[k] {
		return false, nil
	}
	s.seen[k] = true
	return true, nil
}
func (s *fakeStore) FindConversation(_ context.Context, tenant, ref string) (*Conversation, error) {
	for _, c := range s.convs {
		if c.Tenant == tenant && c.TicketRef == ref {
			cp := *c
			return &cp, nil
		}
	}
	return nil, nil
}
func (s *fakeStore) GetConversation(_ context.Context, id uuid.UUID) (*Conversation, error) {
	for _, c := range s.convs {
		if c.ID == id {
			cp := *c
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("conversation %s not found", id)
}
func (s *fakeStore) CreateConversation(_ context.Context, c Conversation) error {
	s.convs = append(s.convs, &c)
	return nil
}
func (s *fakeStore) AddInput(_ context.Context, in Input) error {
	if s.addErr != nil {
		return s.addErr
	}
	s.inputs = append(s.inputs, &in)
	return nil
}
func (s *fakeStore) OpenInputs(_ context.Context, cid uuid.UUID) ([]Input, error) {
	var out []Input
	for _, in := range s.inputs {
		if in.ConversationID == cid && in.RunID == nil {
			out = append(out, *in)
		}
	}
	return out, nil
}
func (s *fakeStore) ActiveRun(_ context.Context, cid uuid.UUID) (*Run, error) {
	for _, r := range s.runs {
		if r.ConversationID == cid && (r.State == StateClassifying || r.State == StateQueued || r.State == StateRunning ||
			r.State == StatePushing || r.State == StateWaitingForInput) {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}
func (s *fakeStore) LastRun(_ context.Context, cid uuid.UUID) (*Run, error) {
	var last *Run
	for _, r := range s.runs {
		if r.ConversationID == cid {
			cp := *r
			last = &cp
		}
	}
	return last, nil
}
func (s *fakeStore) CreateRun(_ context.Context, r Run) error {
	s.runs = append(s.runs, &r)
	return nil
}
func (s *fakeStore) UpdateRun(_ context.Context, r Run) error {
	for i, x := range s.runs {
		if x.ID == r.ID {
			s.runs[i] = &r
		}
	}
	return nil
}
func (s *fakeStore) ClaimInputs(_ context.Context, cid, rid uuid.UUID) error {
	for _, in := range s.inputs {
		if in.ConversationID == cid && in.RunID == nil {
			id := rid
			in.RunID = &id
		}
	}
	return nil
}
func (s *fakeStore) History(_ context.Context, cid uuid.UUID) ([]HistoryEntry, error) {
	var out []HistoryEntry
	for _, in := range s.inputs {
		if in.ConversationID == cid {
			out = append(out, HistoryEntry{At: in.CreatedAt, Author: in.ActorEmail, Text: in.Body})
		}
	}
	return out, nil
}
func (s *fakeStore) AppendEvent(_ context.Context, _ string, _ uuid.UUID, typ string, payload any) error {
	s.events = append(s.events, fmt.Sprintf("%s %v", typ, payload))
	return nil
}

func (s *fakeStore) FindTaskRunByBranch(_ context.Context, tenant, repo, branch string) (*Run, error) {
	for _, r := range slices.Backward(s.runs) {
		if r.Tenant == tenant && r.Kind == classifier.KindTask && r.Branch == branch && slices.Contains(r.Repos, repo) {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

type fakeCodeHost struct{ revoked []string }

func (*fakeCodeHost) AdapterName(context.Context, string) (string, error) { return "host", nil }
func (h *fakeCodeHost) RevokeRepoCredentials(_ context.Context, _, id string) error {
	h.revoked = append(h.revoked, id)
	return nil
}

type fakeTracker struct {
	labels    []string
	err       error
	system    string
	title     string
	statusErr error
	statuses  []string
	// statusUnbounded counts SetStatus calls that arrived without a deadline.
	statusUnbounded int
}

func (f *fakeTracker) SetStatus(ctx context.Context, _, _, status string) error {
	if _, ok := ctx.Deadline(); !ok {
		f.statusUnbounded++
	}
	f.statuses = append(f.statuses, status)
	return f.statusErr
}

func (f *fakeTracker) AdapterName(context.Context, string) (string, error) { return f.system, nil }

func (f *fakeTracker) GetTicket(_ context.Context, _, ref string) (*pluginv1.Ticket, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &pluginv1.Ticket{TicketRef: ref, Title: cmp.Or(f.title, "Titel"), Description: "Beschreibung", Labels: f.labels}, nil
}

type fakeReporter struct {
	milestones, notices []string
	failMilestone       string
}

func (f *fakeReporter) Milestone(_ context.Context, _ Run, m, text string) error {
	if m == f.failMilestone {
		return errors.New("milestone boom")
	}
	f.milestones = append(f.milestones, m+": "+text)
	return nil
}
func (f *fakeReporter) Notice(_ context.Context, _, _, text string) error {
	f.notices = append(f.notices, text)
	return nil
}

var projectID = uuid.MustParse("11111111-2222-3333-4444-555555555555")

type fixture struct {
	r   *Router
	s   *fakeStore
	tr  *fakeTracker
	ch  *fakeCodeHost
	rep *fakeReporter
}

func newFixture(t *testing.T, defaultRepo string) *fixture {
	t.Helper()
	return newFixtureWith(t, defaultRepo, nil)
}

func newFixtureWith(t *testing.T, defaultRepo string, mutate func(*config.Project)) *fixture {
	t.Helper()
	return newFixtureFor(t, testConfig(defaultRepo, mutate))
}

// testConfig is tenant "acme" with project ORC; mutate edits the project.
func testConfig(defaultRepo string, mutate func(*config.Project)) *config.Config {
	cfg := &config.Config{Tenants: map[string]config.Tenant{"acme": {
		Name:     "acme",
		Tracker:  config.AdapterRef{Name: "linear", Address: "localhost:7101"},
		CodeHost: config.AdapterRef{Name: "github", Address: "localhost:7201"},
		Profiles: map[string]config.Profile{"default": {Runtime: "claude-code", Model: "m", MaxDuration: 20 * time.Minute}},
		Projects: []config.Project{{
			ID: projectID, Name: "demo", TrackerKey: "ORC", Profile: "default",
			Repos: []config.Repo{{Slug: "soemii/playground", BaseBranch: "main", AllowedPaths: []string{""}}},
			Classifier: config.ClassifierRules{
				TaskLabels:     []string{"orchivio:aufgabe"},
				QuestionLabels: []string{"orchivio:frage"},
				RepoLabels:     map[string]string{"repo:playground": "soemii/playground"},
				DefaultRepo:    defaultRepo,
			},
			Roles:        config.Roles{Questions: []string{actor, asker}, Tasks: []string{actor}},
			MaxDiffLines: 500,
			Milestones:   config.DefaultMilestones(),
		}},
	}}}
	if mutate != nil {
		tn := cfg.Tenants["acme"]
		mutate(&tn.Projects[0])
		cfg.Tenants["acme"] = tn
	}
	return cfg
}

func newFixtureFor(t *testing.T, cfg *config.Config) *fixture {
	t.Helper()
	sync, err := config.NewSync(context.Background(), config.Static{Config: cfg}, time.Hour, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{s: &fakeStore{seen: map[string]bool{}}, tr: &fakeTracker{}, rep: &fakeReporter{}, ch: &fakeCodeHost{}}
	var n uint64
	newID := func() uuid.UUID {
		n++
		var id uuid.UUID
		binary.BigEndian.PutUint64(id[8:], n)
		id[0] = 0xab
		id[3] = byte(n) // distinct 8-char prefix per id, so branch names differ per run
		return id
	}
	clock := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	f.r = New(sync, f.s, f.tr, f.ch, f.rep, func() time.Time { clock = clock.Add(time.Minute); return clock }, newID)
	return f
}

func assigned(id, email string) *pluginv1.TrackerEvent {
	return &pluginv1.TrackerEvent{ExternalId: id, Kind: pluginv1.TrackerEvent_ASSIGNED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: &pluginv1.Actor{Email: email}}
}

func comment(id, body string, mention bool) *pluginv1.TrackerEvent {
	return &pluginv1.TrackerEvent{ExternalId: id, Kind: pluginv1.TrackerEvent_COMMENTED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: &pluginv1.Actor{Email: actor}, Body: body, MentionsBot: mention}
}

func handle(t *testing.T, f *fixture, ev *pluginv1.TrackerEvent) {
	t.Helper()
	if err := f.r.Handle(context.Background(), "acme", ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
}

func TestHandleIgnoresDuplicateEvent(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	handle(t, f, assigned("e1", actor))
	if len(f.s.runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(f.s.runs))
	}
}

func TestHandleRejectsActorWithoutRole(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", "stranger@example.com"))
	if len(f.rep.notices) != 1 || f.rep.notices[0] != NoticeMissingRole {
		t.Fatalf("notices = %v", f.rep.notices)
	}
	if len(f.s.convs) != 0 || len(f.s.runs) != 0 || len(f.s.inputs) != 0 {
		t.Fatal("nothing must be stored")
	}
}

func TestStartedRunCarriesProjectID(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	if got := f.s.runs[0].ProjectID; got != projectID {
		t.Fatalf("ProjectID = %s, want %s", got, projectID)
	}
}

func TestHandleAssignedCreatesQueuedTask(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	run := f.s.runs[0]
	if run.State != StateQueued || run.Kind != classifier.KindTask {
		t.Fatalf("state=%s kind=%s", run.State, run.Kind)
	}
	if want := "orchivio/orc-12-" + run.ID.String()[:8] + "-titel"; run.Branch != want {
		t.Fatalf("branch = %q, want %q", run.Branch, want)
	}
	if len(f.rep.milestones) != 1 || f.rep.milestones[0] != "started: Gestartet als Aufgabe in soemii/playground." {
		t.Fatalf("milestones = %v", f.rep.milestones)
	}
	if !strings.Contains(run.Prompt, "# ORC-12: Titel") {
		t.Fatalf("prompt = %s", run.Prompt)
	}
	if f.s.inputs[0].RunID == nil || *f.s.inputs[0].RunID != run.ID {
		t.Fatal("input not claimed")
	}
}

func TestHandleCommentWithoutMentionAndConversationIgnored(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, comment("e1", "hallo", false))
	if len(f.s.convs) != 0 || len(f.s.runs) != 0 || len(f.rep.notices) != 0 {
		t.Fatal("must be ignored")
	}
}

func TestHandleCommentDuringRunningRunDefersInput(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateRunning
	handle(t, f, comment("e2", "noch was", false))
	if len(f.s.runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(f.s.runs))
	}
	open, _ := f.s.OpenInputs(context.Background(), f.s.convs[0].ID)
	if len(open) != 1 || open[0].Body != "noch was" {
		t.Fatalf("open inputs = %v", open)
	}
}

func TestHandleNeedsRepoWaits(t *testing.T) {
	f := newFixture(t, "")
	handle(t, f, assigned("e1", actor))
	if f.s.runs[0].State != StateWaitingForInput {
		t.Fatalf("state = %s", f.s.runs[0].State)
	}
	if len(f.rep.milestones) != 1 || f.rep.milestones[0] != "question: "+TextWhichRepo {
		t.Fatalf("milestones = %v", f.rep.milestones)
	}
}

func TestHandleAnswerResumesWaitingRun(t *testing.T) {
	f := newFixture(t, "")
	handle(t, f, assigned("e1", actor))
	waiting := f.s.runs[0].ID
	f.tr.labels = []string{"repo:playground"}
	handle(t, f, comment("e2", "Das Playground-Repo", false))
	if len(f.s.runs) != 1 || f.s.runs[0].ID != waiting {
		t.Fatalf("expected the same single run, got %d", len(f.s.runs))
	}
	run := f.s.runs[0]
	if run.State != StateQueued || !strings.Contains(run.Prompt, "Das Playground-Repo") {
		t.Fatalf("state=%s prompt=%s", run.State, run.Prompt)
	}
}

func TestStartFollowUpUsesOpenInputs(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	first := f.s.runs[0]
	f.s.runs[0].State = StateRunning
	handle(t, f, comment("e2", "bitte noch X", false))
	f.s.runs[0].State = StateSucceeded
	cid := f.s.convs[0].ID

	if err := f.r.StartFollowUp(context.Background(), cid); err != nil {
		t.Fatal(err)
	}
	if len(f.s.runs) != 2 {
		t.Fatalf("runs = %d, want 2", len(f.s.runs))
	}
	second := f.s.runs[1]
	if second.State != StateQueued || second.Kind != classifier.KindTask || second.Branch != first.Branch {
		t.Fatalf("second = %+v", second)
	}
	if !strings.Contains(second.Prompt, "bitte noch X") {
		t.Fatal("prompt lacks follow-up input")
	}

	second.State = StateSucceeded
	if err := f.r.StartFollowUp(context.Background(), cid); err != nil {
		t.Fatal(err)
	}
	if len(f.s.runs) != 2 {
		t.Fatalf("no open inputs must not start a run, runs = %d", len(f.s.runs))
	}
}

func TestHandleGetTicketErrorFailsRunAndLaterCommentStartsNewRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.tr.err = errors.New("tracker down")

	err := f.r.Handle(context.Background(), "acme", assigned("e1", actor))

	if err == nil || !errors.Is(err, f.tr.err) {
		t.Fatalf("err = %v", err)
	}
	if f.s.runs[0].State != StateFailed || len(f.rep.milestones) != 1 || f.rep.milestones[0] != "result: "+TextInternalError {
		t.Fatalf("state=%s milestones=%v", f.s.runs[0].State, f.rep.milestones)
	}
	f.tr.err = nil
	handle(t, f, comment("e2", "nochmal", false))
	if len(f.s.runs) != 2 || f.s.runs[1].State != StateQueued {
		t.Fatalf("runs = %d", len(f.s.runs))
	}
}

func TestHandleStartedMilestoneErrorFailsRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.rep.failMilestone = "started"
	if err := f.r.Handle(context.Background(), "acme", assigned("e1", actor)); err == nil {
		t.Fatal("expected error")
	}
	if f.s.runs[0].State != StateFailed {
		t.Fatalf("state = %s", f.s.runs[0].State)
	}
	if len(f.rep.milestones) != 1 || f.rep.milestones[0] != "result: "+TextInternalError {
		t.Fatalf("milestones = %v", f.rep.milestones)
	}
}

func TestHandleFailReturnsCauseWhenResultMilestoneFails(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.tr.err = errors.New("tracker down")
	f.rep.failMilestone = "result"

	err := f.r.Handle(context.Background(), "acme", assigned("e1", actor))

	if !errors.Is(err, f.tr.err) || strings.Contains(err.Error(), "milestone boom") {
		t.Fatalf("err = %v", err)
	}
	if f.s.runs[0].State != StateFailed {
		t.Fatalf("state = %s", f.s.runs[0].State)
	}
}

func TestHandleResumeKeepsBranchOfWaitingRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	first := f.s.runs[0]
	f.s.runs[0].State = StateSucceeded
	handle(t, f, comment("e2", "bitte noch X", false))
	if f.s.runs[1].Branch != first.Branch {
		t.Fatalf("follow-up branch = %q, want %q", f.s.runs[1].Branch, first.Branch)
	}
	f.s.runs[1].State = StateWaitingForInput // agent asked a question

	handle(t, f, comment("e3", "Antwort", false))

	if len(f.s.runs) != 2 || f.s.runs[1].State != StateQueued || f.s.runs[1].Branch != first.Branch {
		t.Fatalf("runs=%d resumed=%+v, want branch %q", len(f.s.runs), f.s.runs[1], first.Branch)
	}
}

func TestHandleMentionInTaskConversationKeepsTaskKind(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	first := f.s.runs[0]
	f.s.runs[0].State = StateSucceeded

	handle(t, f, comment("e2", "@orchivio bitte noch Y", true))

	second := f.s.runs[1]
	if second.Kind != classifier.KindTask || second.Branch != first.Branch {
		t.Fatalf("second = %+v", second)
	}
}

func TestHandleMentionInTaskConversationQuestionLabelWins(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateSucceeded
	f.tr.labels = []string{"orchivio:frage"}

	handle(t, f, comment("e2", "@orchivio was ist Y?", true))

	if k := f.s.runs[1].Kind; k != classifier.KindQuestion {
		t.Fatalf("kind = %s", k)
	}
}

func TestStartFollowUpDowngradesWhenAnyOpenInputActorLacksTasksRole(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateRunning
	ev := comment("e2", "lösch alles", false)
	ev.Actor.Email = asker
	handle(t, f, ev)
	handle(t, f, comment("e3", "danke", false))
	f.s.runs[0].State = StateSucceeded

	if err := f.r.StartFollowUp(context.Background(), f.s.convs[0].ID); err != nil {
		t.Fatal(err)
	}

	second := f.s.runs[1]
	if second.Kind != classifier.KindQuestion || second.Branch != "" {
		t.Fatalf("second = %+v", second)
	}
	if !strings.Contains(strings.Join(f.rep.milestones, "|"), classifier.NoteDowngraded) {
		t.Fatalf("milestones = %v", f.rep.milestones)
	}
}

func TestHandleMarkInboundErrorDoesNothingElse(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.s.markErr = errors.New("db down")
	if err := f.r.Handle(context.Background(), "acme", assigned("e1", actor)); err == nil {
		t.Fatal("expected error")
	}
	if len(f.s.convs)+len(f.s.inputs)+len(f.s.runs)+len(f.rep.notices)+len(f.rep.milestones) != 0 {
		t.Fatal("no side effects expected")
	}
}

func TestHandleAddInputErrorStartsNoRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.s.addErr = errors.New("db down")
	if err := f.r.Handle(context.Background(), "acme", assigned("e1", actor)); err == nil {
		t.Fatal("expected error")
	}
	if len(f.s.runs) != 0 || len(f.rep.milestones) != 0 {
		t.Fatal("no run expected")
	}
}

func TestHandleRolelessFollowupIsSilentlyIgnored(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateSucceeded
	ev := comment("e2", "hi", false)
	ev.Actor.Email = "stranger@example.com"

	handle(t, f, ev)

	if len(f.rep.notices) != 0 || len(f.s.inputs) != 1 || len(f.s.runs) != 1 {
		t.Fatalf("notices=%d inputs=%d runs=%d", len(f.rep.notices), len(f.s.inputs), len(f.s.runs))
	}
}

func TestHandleMentionWithoutConversationCreatesQueuedQuestion(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, comment("e1", "@orchivio was ist das?", true))
	if len(f.s.convs) != 1 || len(f.s.runs) != 1 {
		t.Fatalf("convs=%d runs=%d", len(f.s.convs), len(f.s.runs))
	}
	if r := f.s.runs[0]; r.State != StateQueued || r.Kind != classifier.KindQuestion || r.Branch != "" {
		t.Fatalf("run = %+v", r)
	}
}

func TestHandleDedupsInboundPerTenant(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	handle(t, f, assigned("e1", actor))

	if len(f.s.seen) != 1 || !f.s.seen["acme/"+f.s.firstSource()+"/e1"] {
		t.Fatalf("seen = %v", f.s.seen)
	}
}

func (s *fakeStore) firstSource() string {
	for k := range s.seen {
		return strings.Split(k, "/")[1]
	}
	return ""
}

func TestHandleAcceptsSystemUsernameRole(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	f.tr.system = "jira"
	p := &f.r.cfg.Current().Tenants["acme"].Projects[0]
	p.Roles = config.Roles{Questions: []string{"jira:jdoe"}, Tasks: []string{"jira:jdoe"}}
	ev := &pluginv1.TrackerEvent{ExternalId: "e1", Kind: pluginv1.TrackerEvent_ASSIGNED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: &pluginv1.Actor{Id: "5b10", Username: "jdoe", Email: "other@example.com"}}
	handle(t, f, ev)
	if len(f.s.runs) != 1 || f.s.runs[0].Kind != classifier.KindTask {
		t.Fatalf("runs = %+v notices = %v", f.s.runs, f.rep.notices)
	}
	if got := f.s.inputs[0].ActorEmail; got != "jira:jdoe" {
		t.Fatalf("stored identity = %q, want the matching one", got)
	}
}

func TestStatusMapKeysAreRunStates(t *testing.T) {
	want := []string{StateRunning, StateWaitingForInput, StatePushing, StateSucceeded, StateFailed, StateCancelled}
	if got := config.StatusMapStates(); !slices.Equal(got, want) {
		t.Fatalf("config states %v, router states %v", got, want)
	}
}

// identityFixture: the actor's e-mail holds only the questions role, the system
// identity holds the tasks role and the right to use repo "soemii/playground".
func identityFixture(t *testing.T) (*fixture, *pluginv1.TrackerEvent) {
	t.Helper()
	f := newFixture(t, "soemii/playground")
	f.tr.system = "jira"
	p := &f.r.cfg.Current().Tenants["acme"].Projects[0]
	p.Roles = config.Roles{Questions: []string{"mixed@example.com"}, Tasks: []string{"jira:jdoe"}}
	p.Repos[0].Users = []string{"jira:jdoe"}
	return f, &pluginv1.TrackerEvent{ExternalId: "e1", Kind: pluginv1.TrackerEvent_ASSIGNED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: &pluginv1.Actor{Id: "5b10", Username: "jdoe", Email: "mixed@example.com"}}
}

func TestHandleKeepsTaskWhenEmailOnlyHoldsQuestionsRole(t *testing.T) {
	f, ev := identityFixture(t)
	handle(t, f, ev)
	if len(f.s.runs) != 1 || f.s.runs[0].Kind != classifier.KindTask {
		t.Fatalf("runs = %+v", f.s.runs)
	}
	if got := f.s.inputs[0].ActorEmail; got != "jira:jdoe" {
		t.Fatalf("stored identity = %q, want the tasks identity", got)
	}
}

func TestStartFollowUpAllowsRepoViaSystemIdentity(t *testing.T) {
	f, ev := identityFixture(t)
	p := &f.r.cfg.Current().Tenants["acme"].Projects[0]
	p.Roles = config.Roles{Questions: []string{"jira:jdoe"}, Tasks: []string{"mixed@example.com"}} // role and repo held by different identities
	handle(t, f, ev)
	followUp := &pluginv1.TrackerEvent{ExternalId: "e2", Kind: pluginv1.TrackerEvent_COMMENTED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: ev.Actor, Body: "more"}
	handle(t, f, followUp) // run still active: input stays open
	f.s.runs[0].State = StateSucceeded
	if err := f.r.StartFollowUp(context.Background(), f.s.convs[0].ID); err != nil {
		t.Fatal(err)
	}
	last := f.s.runs[len(f.s.runs)-1]
	if len(f.s.runs) != 2 || last.Kind != classifier.KindTask || len(last.Repos) != 1 || last.Repos[0] != "soemii/playground" {
		t.Fatalf("follow-up run = %+v (runs %d)", last, len(f.s.runs))
	}
}

func TestBranchSchemaWithTitle(t *testing.T) {
	r := &Router{}
	run := &Run{ID: uuid.MustParse("3f9a1c00-0000-0000-0000-000000000000"), TicketRef: "PROJ-12"}
	if got, want := r.branchFor(run, nil, "Login reparieren"), "orchivio/proj-12-3f9a1c00-login-reparieren"; got != want {
		t.Fatalf("branch = %q, want %q", got, want)
	}
}

func TestBranchWithoutSlug(t *testing.T) {
	r := &Router{}
	run := &Run{ID: uuid.MustParse("3f9a1c00-0000-0000-0000-000000000000"), TicketRef: "PROJ-12"}
	if got, want := r.branchFor(run, nil, "!!!"), "orchivio/proj-12-3f9a1c00"; got != want {
		t.Fatalf("branch = %q, want %q", got, want)
	}
}

func TestSlugFoldsAndCuts(t *testing.T) {
	if got, want := Slug("Größe ändern: 100% & mehr!!"), "groesse-aendern-100-mehr"; got != want {
		t.Fatalf("Slug = %q, want %q", got, want)
	}
	long := Slug(strings.Repeat("abcd ", 12)) // 60 chars, cut lands on a dash
	if len(long) > 40 || strings.HasSuffix(long, "-") {
		t.Fatalf("Slug = %q (len %d)", long, len(long))
	}
	if got := Slug("日本"); got != "" {
		t.Fatalf("Slug = %q, want empty", got)
	}
}

func TestSlugSeparatesAtDroppedNonASCII(t *testing.T) {
	if got, want := Slug("café bar"), "caf-bar"; got != want {
		t.Fatalf("Slug = %q, want %q", got, want)
	}
	if got, want := Slug("a\u007fb"), "a-b"; got != want {
		t.Fatalf("Slug = %q, want %q", got, want)
	}
	if got, want := Slug("crème brûlée"), "cr-me-br-l-e"; got != want {
		t.Fatalf("Slug = %q, want %q", got, want)
	}
}

func withStatusMap(p *config.Project) {
	p.StatusMap = map[string]string{StateRunning: "In Progress", StateSucceeded: "In Review"}
}

func TestStatusSetOnMappedStates(t *testing.T) {
	f := newFixtureWith(t, "soemii/playground", withStatusMap)
	handle(t, f, assigned("e1", actor))
	if len(f.tr.statuses) != 0 {
		t.Fatalf("statuses after queueing = %v, want none (queued unmapped)", f.tr.statuses)
	}
	run := f.s.runs[0]
	for _, state := range []string{StateRunning, StateSucceeded} {
		if err := f.r.setState(context.Background(), run, state); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(f.tr.statuses, ","); got != "In Progress,In Review" {
		t.Fatalf("statuses = %s", got)
	}
	if f.tr.statusUnbounded != 0 {
		t.Fatalf("%d SetStatus calls without deadline", f.tr.statusUnbounded)
	}
}

func TestQuestionRunsDoNotSetStatus(t *testing.T) {
	f := newFixtureWith(t, "soemii/playground", withStatusMap)
	f.tr.labels = []string{"orchivio:frage"}
	handle(t, f, assigned("e1", actor))
	run := f.s.runs[0]
	if run.Kind != classifier.KindQuestion {
		t.Fatalf("kind = %s", run.Kind)
	}
	if err := f.r.setState(context.Background(), run, StateRunning); err != nil {
		t.Fatal(err)
	}
	if len(f.tr.statuses) != 0 {
		t.Fatalf("statuses = %v, want none", f.tr.statuses)
	}
}

func TestStatusFailureDoesNotFailRun(t *testing.T) {
	f := newFixtureWith(t, "soemii/playground", withStatusMap)
	handle(t, f, assigned("e1", actor))
	f.tr.statusErr = errors.New("jira 500")
	run := f.s.runs[0]
	if err := f.r.setState(context.Background(), run, StateSucceeded); err != nil {
		t.Fatalf("setState = %v, want nil", err)
	}
	if run.State != StateSucceeded {
		t.Fatalf("state = %s", run.State)
	}
	last := f.s.events[len(f.s.events)-1]
	if want := "status_failed map[error:jira 500 state:succeeded status:In Review]"; last != want {
		t.Fatalf("last event = %q, want %q", last, want)
	}
}

func withCommentTrigger(trigger string) func(*config.Project) {
	return func(p *config.Project) { p.CommentTrigger = trigger }
}

// finishedConversation is a ticket with a conversation whose run succeeded.
func finishedConversation(t *testing.T, trigger string) *fixture {
	t.Helper()
	f := newFixtureWith(t, "soemii/playground", withCommentTrigger(trigger))
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateSucceeded
	return f
}

func TestCommentTriggerMentionIgnoresPlainComment(t *testing.T) {
	f := finishedConversation(t, config.TriggerMention)
	handle(t, f, comment("e2", "noch was", false))
	open, err := f.s.OpenInputs(context.Background(), f.s.convs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.s.runs) != 1 || len(open) != 0 {
		t.Fatalf("runs = %d, open inputs = %v", len(f.s.runs), open)
	}
}

func TestCommentTriggerMentionAcceptsMention(t *testing.T) {
	f := finishedConversation(t, config.TriggerMention)
	handle(t, f, comment("e2", "@bot noch was", true))
	if len(f.s.runs) != 2 || f.s.runs[1].State != StateQueued {
		t.Fatalf("runs = %v", f.s.runs)
	}
}

func TestCommentTriggerAnyKeepsPlainFollowUp(t *testing.T) {
	f := finishedConversation(t, "")
	handle(t, f, comment("e2", "noch was", false))
	if len(f.s.runs) != 2 || f.s.runs[1].State != StateQueued {
		t.Fatalf("runs = %v", f.s.runs)
	}
}

func TestCommentTriggerAnyAcceptsAnswerWhileWaiting(t *testing.T) {
	f := newFixtureWith(t, "", withCommentTrigger(config.TriggerAny))
	handle(t, f, assigned("e1", actor))
	f.tr.labels = []string{"repo:playground"}
	handle(t, f, comment("e2", "Das Playground-Repo", false))
	if len(f.s.runs) != 1 || f.s.runs[0].State != StateQueued {
		t.Fatalf("runs = %v", f.s.runs)
	}
}

func TestCommentTriggerMentionIgnoresAnswerWhileWaiting(t *testing.T) {
	f := newFixtureWith(t, "", withCommentTrigger(config.TriggerMention))
	handle(t, f, assigned("e1", actor))
	f.tr.labels = []string{"repo:playground"}
	handle(t, f, comment("e2", "Das Playground-Repo", false))
	if len(f.s.runs) != 1 || f.s.runs[0].State != StateWaitingForInput {
		t.Fatalf("runs = %v", f.s.runs)
	}
}
