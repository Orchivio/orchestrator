package router

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/orchivio/orchestrator/internal/config"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
)

const statusCancelled = "Canceled"

func withCancelStatus(p *config.Project) {
	p.StatusMap = map[string]string{StateCancelled: statusCancelled}
}

func unassigned(id, email string) *pluginv1.TrackerEvent {
	return &pluginv1.TrackerEvent{ExternalId: id, Kind: pluginv1.TrackerEvent_UNASSIGNED, TicketRef: "ORC-12", ProjectKey: "ORC",
		Actor: &pluginv1.Actor{Email: email}}
}

func cancelledNotice(run *Run) string { return "Run abgebrochen.\n\nRun-ID: `" + run.ID.String() + "`" }

func TestCancelQueuedRunIsImmediate(t *testing.T) {
	f := newFixtureWith(t, "soemii/playground", withCancelStatus)
	handle(t, f, assigned("e1", actor))
	run := *f.s.runs[0]

	if err := f.r.Cancel(context.Background(), &run, "api"); err != nil {
		t.Fatal(err)
	}
	if got := f.s.runs[0].State; got != StateCancelled {
		t.Fatalf("state = %s", got)
	}
	if !slices.Equal(f.tr.statuses, []string{statusCancelled}) {
		t.Errorf("statuses = %v", f.tr.statuses)
	}
	if !slices.Equal(f.rep.notices, []string{cancelledNotice(&run)}) {
		t.Errorf("notices = %q", f.rep.notices)
	}
	if !slices.Contains(f.s.events, "run_cancelled map[by:api]") || !slices.Contains(f.s.events, "run.state map[state:cancelled]") {
		t.Errorf("events = %v", f.s.events)
	}
}

func TestCancelRunningRunOnlyFlagsIt(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateRunning
	run := *f.s.runs[0]

	if err := f.r.Cancel(context.Background(), &run, "api"); err != nil {
		t.Fatal(err)
	}
	if got := f.s.runs[0]; got.State != StateRunning || !got.CancelRequested {
		t.Fatalf("run = %s cancel_requested=%v", got.State, got.CancelRequested)
	}
	if len(f.rep.notices) != 0 {
		t.Errorf("notices before the worker stopped = %v", f.rep.notices)
	}
}

func TestCancelFinishedRunIsErrRunFinished(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateSucceeded
	run := *f.s.runs[0]

	if err := f.r.Cancel(context.Background(), &run, "api"); !errors.Is(err, ErrRunFinished) {
		t.Fatalf("err = %v", err)
	}
}

func TestCancelledRunRevokesCredentials(t *testing.T) {
	f := newFixture(t, "")
	handle(t, f, assigned("e1", actor)) // waiting for a repo: a waiting run keeps its credentials
	f.s.issued = []string{"c1", "c2"}
	run := *f.s.runs[0]

	if err := f.r.Cancel(context.Background(), &run, "api"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.ch.revoked, []string{"c1", "c2"}) {
		t.Fatalf("revoked = %v", f.ch.revoked)
	}
}

func TestUnassignCancelsActiveRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	handle(t, f, unassigned("e2", actor))
	if got := f.s.runs[0].State; got != StateCancelled {
		t.Fatalf("state = %s", got)
	}
	if !slices.Contains(f.s.events, "run_cancelled map[by:unassign]") {
		t.Errorf("events = %v", f.s.events)
	}
}

func TestUnassignWithoutActiveRunDoesNothing(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateSucceeded
	handle(t, f, unassigned("e2", actor))
	handle(t, f, unassigned("e3", actor)) // no conversation in another ticket is the same path: nothing active
	if len(f.rep.notices) != 0 || len(f.s.runs) != 1 || f.s.runs[0].State != StateSucceeded {
		t.Fatalf("notices = %v runs = %d state = %s", f.rep.notices, len(f.s.runs), f.s.runs[0].State)
	}
}

func TestStopCommentCancels(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	handle(t, f, comment("e2", "@bot Stopp ", true))
	if got := f.s.runs[0].State; got != StateCancelled {
		t.Fatalf("state = %s", got)
	}
	if len(f.s.inputs) != 1 || len(f.s.runs) != 1 {
		t.Fatalf("inputs = %d runs = %d, want the stop comment neither as input nor as run", len(f.s.inputs), len(f.s.runs))
	}
	if !slices.Contains(f.s.events, "run_cancelled map[by:comment]") {
		t.Errorf("events = %v", f.s.events)
	}
}

func TestStopCommentWithoutRoleKeepsRun(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	stop := comment("e2", "@bot stop", true)
	stop.Actor = &pluginv1.Actor{Email: asker} // questions role, not tasks
	handle(t, f, stop)
	if got := f.s.runs[0].State; got != StateQueued {
		t.Fatalf("state = %s", got)
	}
	if !slices.Equal(f.rep.notices, []string{NoticeMissingRole}) {
		t.Errorf("notices = %v", f.rep.notices)
	}
	if len(f.s.inputs) != 1 {
		t.Errorf("inputs = %d, want the stop comment not stored", len(f.s.inputs))
	}
}

func TestNonStopMentionStillFollowsUp(t *testing.T) {
	f := newFixture(t, "soemii/playground")
	handle(t, f, assigned("e1", actor))
	f.s.runs[0].State = StateRunning
	handle(t, f, comment("e2", "@bot stopp bitte nicht", true))
	if got := f.s.runs[0]; got.State != StateRunning || got.CancelRequested {
		t.Fatalf("run = %s cancel_requested=%v", got.State, got.CancelRequested)
	}
	open, _ := f.s.OpenInputs(context.Background(), f.s.convs[0].ID)
	if len(open) != 1 || open[0].Body != "@bot stopp bitte nicht" {
		t.Fatalf("open inputs = %v", open)
	}
}

func TestIsStopComment(t *testing.T) {
	for body, want := range map[string]bool{
		"@bot Stopp ": true, "stop": true, " ABBRECHEN": true, "@orchivio cancel": true, "@a @b stop": true,
		"@bot stopp bitte nicht": false, "stopp!": false, "@bot": false, "": false, "bitte stop": false,
	} {
		if got := IsStopComment(body); got != want {
			t.Errorf("IsStopComment(%q) = %v, want %v", body, got, want)
		}
	}
}
