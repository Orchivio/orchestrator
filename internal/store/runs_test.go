package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/orchivio/orchestrator/internal/admin"
	"github.com/orchivio/orchestrator/internal/router"
)

func newProjectRun(t *testing.T, s *Store, c router.Conversation, project uuid.UUID, ticket, state string, created time.Time) router.Run {
	t.Helper()
	ctx := context.Background()
	r := router.Run{ID: uuid.New(), Tenant: c.Tenant, ConversationID: c.ID, Project: c.Project, ProjectID: project, TicketRef: ticket,
		Kind: "task", State: state, CreatedAt: created, UpdatedAt: created}
	if err := s.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestListProjectRunsKeysetPagesAreStable(t *testing.T) {
	s, project, ctx := newStore(t), uuid.New(), context.Background()
	c := newConversation(t, s)
	for range 5 {
		newProjectRun(t, s, c, project, "RES-1", "running", base)
	}
	var seen []uuid.UUID
	var after *admin.RunCursor
	for page := 0; page < 3; page++ {
		got, err := s.ListProjectRuns(ctx, c.Tenant, project, admin.RunFilter{}, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range got {
			seen = append(seen, r.ID)
		}
		after = &admin.RunCursor{CreatedAt: got[len(got)-1].CreatedAt, ID: got[len(got)-1].ID}
	}
	unique := map[uuid.UUID]bool{}
	for _, id := range seen {
		unique[id] = true
	}
	if len(seen) != 5 || len(unique) != 5 {
		t.Errorf("seen %d ids, %d unique, want 5/5", len(seen), len(unique))
	}
}

func TestListProjectRunsFiltersAndScopes(t *testing.T) {
	s, project, ctx := newStore(t), uuid.New(), context.Background()
	c := newConversation(t, s)
	other := newConversation(t, s)
	want := newProjectRun(t, s, c, project, "RES-1", "failed", base)
	newProjectRun(t, s, c, project, "RES-2", "failed", base.Add(time.Minute))
	newProjectRun(t, s, c, project, "RES-1", "running", base.Add(2*time.Minute))
	newProjectRun(t, s, c, uuid.New(), "RES-1", "failed", base) // other project
	newProjectRun(t, s, c, uuid.Nil, "RES-1", "failed", base)   // no project
	newProjectRun(t, s, other, project, "RES-1", "failed", base)

	got, err := s.ListProjectRuns(ctx, c.Tenant, project, admin.RunFilter{Ticket: "RES-1", State: "failed"}, nil, 10)
	if err != nil || len(got) != 1 || got[0].ID != want.ID {
		t.Fatalf("got %+v, err %v, want only %s", got, err, want.ID)
	}
	if all, _ := s.ListProjectRuns(ctx, c.Tenant, project, admin.RunFilter{}, nil, 10); len(all) != 3 || all[0].State != "running" {
		t.Errorf("all = %+v, want 3 newest first", all)
	}
}

func TestGetProjectRunScopesAndReturnsEvents(t *testing.T) {
	s, project, ctx := newStore(t), uuid.New(), context.Background()
	c := newConversation(t, s)
	r := newProjectRun(t, s, c, project, "RES-1", "running", base)
	orphan := newProjectRun(t, s, c, uuid.Nil, "RES-1", "running", base)
	if err := s.AppendEvent(ctx, c.Tenant, r.ID, "message", json.RawMessage(`{"text":"hi"}`)); err != nil {
		t.Fatal(err)
	}

	got, events, err := s.GetProjectRun(ctx, c.Tenant, project, r.ID)
	if err != nil || got.ID != r.ID || len(events) != 1 || events[0].Type != "message" {
		t.Fatalf("got %+v %+v err %v", got, events, err)
	}
	for name, call := range map[string]func() error{
		"other project": func() error { _, _, err := s.GetProjectRun(ctx, c.Tenant, uuid.New(), r.ID); return err },
		"other tenant":  func() error { _, _, err := s.GetProjectRun(ctx, "x", project, r.ID); return err },
		"no project id": func() error { _, _, err := s.GetProjectRun(ctx, c.Tenant, project, orphan.ID); return err },
		"unknown run":   func() error { _, _, err := s.GetProjectRun(ctx, c.Tenant, project, uuid.New()); return err },
	} {
		if err := call(); !errors.Is(err, admin.ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
}

func TestCancelRunEndsQueuedAndFlagsRunning(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	c := newConversation(t, s)
	queued := newRun(t, s, c, router.StateQueued, base)
	running := newRun(t, s, c, router.StateRunning, base)
	until := base.Add(time.Minute)
	running.LeaseOwner, running.LeaseUntil = "w1", &until
	if err := s.UpdateRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	finished := newRun(t, s, c, router.StateSucceeded, base)
	pushing := newRun(t, s, c, router.StatePushing, base)

	got, err := s.CancelRun(ctx, queued.ID)
	if err != nil || got.State != router.StateCancelled || got.CancelRequested {
		t.Fatalf("queued: %+v, %v", got, err)
	}
	got, err = s.CancelRun(ctx, running.ID)
	if err != nil || got.State != router.StateRunning || !got.CancelRequested {
		t.Fatalf("running: %+v, %v", got, err)
	}
	if got, err := s.CancelRun(ctx, finished.ID); err != nil || got != nil {
		t.Fatalf("finished: %+v, %v", got, err)
	}
	// pushing is past the point of no return: the finished run wins
	if got, err := s.CancelRun(ctx, pushing.ID); err != nil || got != nil {
		t.Fatalf("pushing: %+v, %v", got, err)
	}
	// UpdateRun keeps the flag: the worker's own writes must not clear it.
	if err := s.UpdateRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.GetRun(ctx, running.ID); !again.CancelRequested {
		t.Fatal("UpdateRun cleared cancel_requested")
	}
}

func TestExpiredCancelRequestedRunIsCancelledNotReleased(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	c := newConversation(t, s)
	run := newRun(t, s, c, router.StateRunning, base)
	until := base.Add(time.Minute)
	run.LeaseOwner, run.LeaseUntil = "w1", &until
	if err := s.UpdateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CancelRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	later := until.Add(time.Minute)
	s.now = func() time.Time { return later }
	for {
		r, err := s.LeaseNext(ctx, "w2", later.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			break
		}
		if r.ID == run.ID {
			t.Fatal("cancel_requested run re-leased")
		}
	}

	expired, err := s.CancelExpired(ctx, later)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(expired, func(r router.Run) bool { return r.ID == run.ID }) // other tests' runs may be swept too
	if i < 0 || expired[i].State != router.StateCancelled {
		t.Fatalf("expired = %+v", expired)
	}
	again, _ := s.CancelExpired(ctx, later)
	if slices.ContainsFunc(again, func(r router.Run) bool { return r.ID == run.ID }) {
		t.Fatal("run swept twice")
	}
}

func TestCancelFlagWinsOverOutcome(t *testing.T) {
	s, ctx := newStore(t), context.Background()
	c := newConversation(t, s)
	run := newRun(t, s, c, router.StateRunning, base)
	if _, err := s.CancelRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}

	run.State = router.StateSucceeded
	if ok, err := s.UpdateRunUnlessCancelled(ctx, run); err != nil || ok {
		t.Fatalf("outcome written over cancel: %v, %v", ok, err)
	}
	first, err := s.CancelFlagged(ctx, run.ID)
	if err != nil || first == nil || first.State != router.StateCancelled {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if second, err := s.CancelFlagged(ctx, run.ID); err != nil || second != nil {
		t.Fatalf("second = %+v, %v", second, err)
	}
	other := newRun(t, s, c, router.StateRunning, base)
	other.State = router.StateSucceeded
	if ok, err := s.UpdateRunUnlessCancelled(ctx, other); err != nil || !ok {
		t.Fatalf("unflagged run not written: %v, %v", ok, err)
	}
}
