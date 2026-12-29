package workflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func exampleProgram(t *testing.T) *Program {
	t.Helper()
	p, ps := Check(loadExamples(t))
	if p == nil {
		t.Fatal(joinProblems(ps))
	}
	return p
}

func program(t *testing.T, files map[string]string) *Program {
	t.Helper()
	p, ps := checkFiles(t, files)
	if p == nil {
		t.Fatal(joinProblems(ps))
	}
	return p
}

func TestNext(t *testing.T) {
	p := exampleProgram(t)
	failed := Scope{Result: map[string]any{"passed": false, "output": "boom"}}
	cases := map[string]struct {
		workflow, stage string
		sc              Scope
		used            map[string]int
		want            Choice
	}{
		"first match": {"build", "test", Scope{Result: map[string]any{"passed": true}}, nil,
			Choice{Edge: 0, Condition: "result.passed", To: "reviews", Input: map[string]any{}}},
		"else with input": {"build", "test", failed, map[string]int{EdgeKey("test", 1): 2},
			Choice{Edge: 1, Condition: "else", To: "implement", Input: map[string]any{"feedback": "boom"}}},
		"exhausted": {"build", "test", failed, map[string]int{EdgeKey("test", 1): 3},
			Choice{Edge: 1, Condition: "else", To: "ask", Input: map[string]any{}, Exhausted: true}},
		"list result": {"build", "reviews", Scope{Result: []any{map[string]any{"passed": true}}}, nil,
			Choice{Edge: 0, Condition: "results.all(r, r.passed)", To: "openPr", Input: map[string]any{}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := p.Next(c.workflow, c.stage, c.sc, c.used)
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, %v, want %+v", got, err, c.want)
			}
		})
	}
	p = program(t, map[string]string{"m": assigned + "start: a\nstages:\n  a: { next: [{ if: ticket.title == 'x', to: end }] }\n"})
	if _, err := p.Next("m", "a", Scope{Ticket: map[string]any{"title": "y"}}, nil); !errors.Is(err, ErrNoMatch) {
		t.Errorf("error = %v", err)
	}
	if _, err := p.Next("m", "a", Scope{Ticket: map[string]any{}}, nil); err == nil || !strings.Contains(err.Error(), "ticket.title") {
		t.Errorf("error = %v", err)
	}
}

func TestStarts(t *testing.T) {
	p := exampleProgram(t)
	sc := Scope{Event: map[string]any{"from": "Backlog", "to": "Ready for Dev"}, Ticket: map[string]any{"labels": []any{}}}
	trigger, reason, err := p.Starts("main", "ticket.status_changed", sc, []string{"developers"})
	if err != nil || trigger == nil || reason != "" {
		t.Errorf("got %v, %q, %v", trigger, reason, err)
	}
	other := Scope{Event: map[string]any{"from": "x", "to": "Done"}, Ticket: sc.Ticket}
	for name, c := range map[string]struct {
		event  string
		sc     Scope
		groups []string
		want   string
	}{
		"condition": {"ticket.status_changed", other, []string{"developers"}, "condition is false: event.to =="},
		"group":     {"ticket.status_changed", sc, []string{"support"}, "allowed only for developers"},
		"event":     {"ticket.commented", sc, []string{"developers"}, "no trigger for ticket.commented"},
	} {
		trigger, reason, err := p.Starts("main", c.event, c.sc, c.groups)
		if err != nil || trigger != nil || !strings.Contains(reason, c.want) {
			t.Errorf("%s: %v, %q, %v", name, trigger, reason, err)
		}
	}
}

func TestWake(t *testing.T) {
	p := exampleProgram(t)
	starter := &Allow{Groups: []string{"developers"}}
	approve := Scope{Event: map[string]any{"command": "approve", "text": ""}, Ticket: map[string]any{}}
	got, ok, err := p.Wake("feature", "approval", approve, "ticket.commented", []string{"leads"}, starter, nil)
	if err != nil || !ok || got.To != "build" || got.Edge != 1 {
		t.Errorf("got %+v, %v, %v", got, ok, err)
	}
	if _, ok, _ = p.Wake("feature", "approval", approve, "ticket.commented", []string{"developers"}, starter, nil); ok {
		t.Error("woken by the wrong group")
	}
	p = program(t, map[string]string{"m": assigned + "start: a\nstages:\n  a: { waitFor: [{ event: ticket.commented, to: end }], timeout: 1d, onTimeout: fail }\n"})
	for group, want := range map[string]bool{"developers": true, "leads": false} {
		if _, ok, err := p.Wake("m", "a", approve, "ticket.commented", []string{group}, starter, nil); ok != want || err != nil {
			t.Errorf("%s: %v, %v", group, ok, err)
		}
	}
}
