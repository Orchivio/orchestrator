package workflow

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A loop variable may not hide a built-in name; the analysis of expressions
// relies on these names.
func TestLoopVariableMustNotHideBuiltin(t *testing.T) {
	branches := onAssigned + "  a:\n    parallel: { x: { agent: dev, access: read, check: true }, y: { run: { commands: [ls] } } }\n    next: [{ if: '%s', to: end }, { else: end }]\n"
	for cond, name := range map[string]string{
		`results.all(stages, stages.passed)`:                         "stages",
		`results.exists(r, results.all(ticket, ticket.passed))`:      "ticket",
		`results.filter(event, event.passed) == []`:                  "event",
		`size(results.map(input, input.passed)) > 0`:                 "input",
		`results.exists_one(result, result.passed) || result == nil`: "",
	} {
		ps := scopeProblems(t, fmt.Sprintf(branches, cond), true)
		if name == "" { // another mistake in the same expression, only must not panic
			continue
		}
		wantProblems(t, ps, fmt.Sprintf("7: error: name %q is taken", name))
	}
	wantProblems(t, scopeProblems(t, fmt.Sprintf(branches, `results.all(r, r.passed)`), true))
}

func TestSimulateForEachWaits(t *testing.T) {
	p := program(t, map[string]string{
		"m": assigned + "start: review\nstages:\n  review: { workflow: s, forEach: '[\"x\", \"y\"]', as: e, key: e, maxItems: 9, next: [{ else: merge }] }\n" +
			"  merge: { action: pr.merge, next: [{ else: end }] }\n",
		"s": "start: approval\nstages:\n  approval: { waitFor: [{ event: ticket.commented, allow: [a], to: end }], timeout: 1d, onTimeout: fail }\n"})
	const start = "event: { type: ticket.assigned, groups: [a] }\nticket: { ref: A-1 }\n"
	const answer = "{ type: ticket.commented, groups: [a] }"
	tr := simulate(t, p, "m", start+"events: { 'review[y]/approval': ["+answer+"] }\n")
	wantTrace(t, tr, "waiting", "review[y]/approval") // y goes on, merge does not start
	if !strings.Contains(tr.Reason, "review[x]/approval") {
		t.Errorf("reason = %s", tr.Reason)
	}
	tr = simulate(t, p, "m", start+"events: { review/approval: ["+answer+"] }\n")
	wantTrace(t, tr, "end", "review[x]/approval", "review[y]/approval", "review", "merge")
}

// An entry that asks a person is not finished either.
func TestSimulateForEachAsks(t *testing.T) {
	p := program(t, map[string]string{
		"m": nightly + "start: a\nstages:\n  a: { workflow: s, forEach: '[\"x\", \"y\"]', as: e, key: e, maxItems: 9, next: [{ else: b }] }\n  b: { action: pr.open, next: [{ else: end }] }\n",
		"s": "start: c\nstages:\n  c: { action: pr.merge, next: [{ if: result.merged, to: end }, { else: ask }] }\n"})
	tr := simulate(t, p, "m", "event: { type: cron }\nresults: { 'a[x]/c': { merged: false }, a/c: { merged: true } }\n")
	wantTrace(t, tr, "ask", "a[x]/c", "a[y]/c")
}

func TestSimulateForEachGoesOnAfterFailure(t *testing.T) {
	p := program(t, map[string]string{
		"m": nightly + "start: a\nstages:\n  a: { workflow: s, forEach: '[\"x\", \"y\"]', as: e, key: e, maxItems: 9, next: [{ else: b }] }\n  b: { action: pr.open, next: [{ else: end }] }\n",
		"s": "start: c\nstages:\n  c: { action: pr.merge, next: [{ if: result.merged, to: end }, { else: fail }] }\n"})
	tr := simulate(t, p, "m", "event: { type: cron }\nresults: { 'a[x]/c': { merged: false }, a/c: { merged: true } }\n")
	wantTrace(t, tr, "end", "a[x]/c", "a[y]/c", "a", "b")
}

func TestTernaryNeedsTicketInElse(t *testing.T) {
	for src, want := range map[string]bool{
		`ticket != null ? "ok" : ticket.status`:              true,
		`ticket != null ? ticket.status : "ok"`:              false,
		`ticket == null ? "ok" : ticket.status`:              false,
		`ticket == null ? ticket.status : "ok"`:              true,
		`ints == [] ? "ok" : ticket.status`:                  true,
		`ticket != null && ints == [] ? "a" : ticket.status`: true,
		`ticket == null || ints == [] ? "a" : ticket.status`: false,
	} {
		x, err := testEnv(t).Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if got := x.NeedsTicket(); got != want {
			t.Errorf("%s: %v", src, got)
		}
		if _, err := x.Eval(map[string]any{"ticket": nil, "ints": []any{}}); (err != nil) && !want {
			t.Errorf("%s: passes the check but fails: %v", src, err)
		}
	}
}

func TestParallelBranchNameIsReserved(t *testing.T) {
	w := mustParse(t, onAssigned+"  a:\n    parallel:\n      x: { agent: dev, access: read, prompt: hi, result: { name: { type: string } } }\n      y: { run: { commands: [ls] } }\n    next: [{ else: end }]\n")
	wantProblems(t, checkStructure(testSet(t, w), w), `7: error: result field "name" is reserved in parallel branches`)
	w = mustParse(t, onAssigned+"  a: { agent: dev, access: read, prompt: hi, result: { name: { type: string } }, next: [{ else: end }] }\n")
	wantProblems(t, checkStructure(testSet(t, w), w))
}

func TestSimulateEventNeedsTicket(t *testing.T) {
	p := program(t, map[string]string{"m": nightly + "start: w\nstages:\n  w: { waitFor: [{ event: ticket.commented, allow: [a], to: say }], timeout: 1d, onTimeout: fail }\n" +
		"  say: { action: ticket.comment, with: { text: '${{ ticket.title }}' }, next: [{ else: end }] }\n"})
	const doc = "event: { type: cron }\nevents: { w: [{ type: ticket.commented, groups: [a] }] }\n"
	if _, err := p.Simulate("m", parseCase(t, doc)); err == nil || !strings.Contains(err.Error(), `events: "w": ticket.commented needs a ticket`) {
		t.Errorf("err = %v", err)
	}
	wantTrace(t, simulate(t, p, "m", doc+"ticket: { title: hi }\n"), "end", "w", "say")
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		30 * time.Second: "30s", 90 * time.Second: "1m30s", 10 * time.Minute: "10m", 20 * time.Hour: "20h",
		90 * time.Minute: "1h30m", time.Hour + 10*time.Second: "1h0m10s", 48 * time.Hour: "2d",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("%v: %s, want %s", d, got, want)
		}
	}
}

func TestDiagramIDsAreUnique(t *testing.T) {
	branch := "{ parallel: { %s: { agent: dev, access: read, check: true }, z: { run: { commands: [ls] } } }, next: [{ else: end }] }\n"
	w := mustParse(t, onAssigned+"  a: "+fmt.Sprintf(branch, "left")+"  a_left: "+fmt.Sprintf(branch, "x")+"  a_left_x: { next: [{ else: end }] }\n  b: "+
		fmt.Sprintf(branch, "c_d")+"  b_c: "+fmt.Sprintf(branch, "d"))
	seen := map[string]bool{}
	for _, line := range strings.Split(Diagram(w), "\n") {
		line = strings.TrimPrefix(strings.TrimSpace(line), "subgraph ")
		if strings.Contains(line, "-->") || strings.Contains(line, "-.->") || !strings.Contains(line, `"`) {
			continue
		}
		id := line[:strings.IndexAny(line, "[({")]
		if seen[id] {
			t.Errorf("id %s is used twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 15 {
		t.Errorf("%d ids: %v", len(seen), seen)
	}
}
