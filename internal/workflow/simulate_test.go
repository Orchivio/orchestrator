package workflow

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
)

func parseCase(t *testing.T, doc string) *Case {
	t.Helper()
	c, ps := ParseCase("case.yaml", []byte(doc))
	wantProblems(t, ps)
	return c
}

func caseFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/cases/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func simulate(t *testing.T, p *Program, workflow, doc string) *Trace {
	t.Helper()
	tr, err := p.Simulate(workflow, parseCase(t, doc))
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func paths(tr *Trace) []string {
	var out []string
	for _, s := range tr.Steps {
		if s.Note == "" {
			out = append(out, s.Path)
		}
	}
	return out
}

func wantTrace(t *testing.T, tr *Trace, outcome string, want ...string) {
	t.Helper()
	if tr.Outcome != outcome || !reflect.DeepEqual(paths(tr), want) {
		t.Errorf("outcome %s (%s)\ngot  %v\nwant %v", tr.Outcome, tr.Reason, paths(tr), want)
	}
}

func TestSimulateBug(t *testing.T) {
	tr := simulate(t, exampleProgram(t), "main", caseFile(t, "bug"))
	wantTrace(t, tr, "end", "route", "bug/implement", "bug/test", "bug/implement", "bug/test", "bug/reviews", "bug/openPr", "bug/report", "bug")
	if s := tr.Steps[3]; s.Visit != 2 || !strings.Contains(s.Text, "NullPointerException") || s.To != "test" {
		t.Errorf("second implement = %+v", s)
	}
	if s := tr.Steps[7]; s.Text != `PR: ["https://example.invalid/pr/1"]` {
		t.Errorf("report = %+v", s)
	}
}

func TestSimulateFeature(t *testing.T) {
	tr := simulate(t, exampleProgram(t), "main", caseFile(t, "feature"))
	wantTrace(t, tr, "end", "route", "feature/triage", "feature/plan", "feature/announce", "feature/approval", "feature/plan",
		"feature/announce", "feature/approval", "feature/build/implement", "feature/build/test", "feature/build/reviews",
		"feature/build/openPr", "feature/build/report", "feature/build", "feature")
	var plans, notes, builds []string
	for _, s := range tr.Steps {
		switch {
		case s.Note != "":
			notes = append(notes, s.Path+": "+s.Note)
		case s.Path == "feature/plan":
			plans = append(plans, s.Text)
		case s.Path == "feature/build/implement":
			builds = append(builds, s.Text)
		}
	}
	if !strings.Contains(plans[1], "too big") || strings.Contains(plans[0], "too big") {
		t.Errorf("plans = %q", plans)
	}
	if len(builds) != 1 || !strings.HasPrefix(builds[0], "Plan B\n") {
		t.Errorf("builds = %q", builds)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "ticket.commented did not match") {
		t.Errorf("notes = %q", notes)
	}
}

func TestSimulateExhausted(t *testing.T) {
	doc := strings.Replace(caseFile(t, "bug"), "    - { exitCode: 1, passed: false, output: NullPointerException }\n    - { exitCode: 0, passed: true }\n", "    { passed: false }\n", 1)
	tr := simulate(t, exampleProgram(t), "main", doc)
	n := 0
	for _, p := range paths(tr) {
		if p == "bug/implement" {
			n++
		}
	}
	if tr.Outcome != "ask" || n != 4 || !strings.Contains(tr.Reason, "bug/test") || !strings.Contains(tr.Reason, "3 attempts") {
		t.Errorf("outcome %s (%s), %d visits", tr.Outcome, tr.Reason, n)
	}
}

func TestSimulateNotStarted(t *testing.T) {
	tr := simulate(t, exampleProgram(t), "main", strings.Replace(caseFile(t, "bug"), "[developers]", "[support]", 1))
	if tr.Outcome != "not started" || !strings.Contains(tr.Reason, "developers") || len(tr.Steps) != 0 {
		t.Errorf("trace = %+v", tr)
	}
}

func TestSimulateWaiting(t *testing.T) {
	doc := caseFile(t, "feature")
	tr := simulate(t, exampleProgram(t), "main", doc[:strings.Index(doc, "    - { type: ticket.status_changed")])
	if tr.Outcome != "waiting" || !strings.Contains(tr.Reason, "feature/approval") {
		t.Errorf("outcome %s (%s)", tr.Outcome, tr.Reason)
	}
	tr = simulate(t, exampleProgram(t), "main", strings.Replace(doc, "{ type: ticket.status_changed, to: Approved, groups: [leads] }", "{ type: timeout }", 1))
	if tr.Outcome != "fail" || !strings.Contains(tr.Reason, "14d") {
		t.Errorf("outcome %s (%s)", tr.Outcome, tr.Reason)
	}
}

func TestSimulateCaseErrors(t *testing.T) {
	bug := caseFile(t, "bug")
	for want, doc := range map[string]string{
		`no result for "bug/test" (visit 2)`:                   strings.Replace(bug, "    - { exitCode: 0, passed: true }\n", "", 1),
		`no result for "bug/implement" (visit 1)`:              strings.Replace(bug, "  bug/implement: { text: ok, changedFiles: [a.go] }\n", "", 1),
		`results: no stage "bug/tset"`:                         bug + "  bug/tset: {}\n",
		`results: no stage "nope/x"`:                           bug + "  nope/x: {}\n",
		`events: "bug/test" does not wait`:                     bug + "events: { bug/test: [{ type: timeout }] }\n",
		`result for "bug/implement": changedFiles: missing`:    strings.Replace(bug, ", changedFiles: [a.go]", "", 1),
		`result for "bug/reviews": security: missing`:          strings.Replace(bug, ", security: { passed: true }", "", 1),
		`result for "feature/triage": size: want one of small`: strings.Replace(caseFile(t, "feature"), "size: large", "size: huge", 1),
		`ticket.assigned needs a ticket`:                       "event: { type: ticket.assigned }\ngroups: [developers]\n",
	} {
		_, err := exampleProgram(t).Simulate("main", parseCase(t, doc))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %s", err, want)
		}
	}
	if _, err := exampleProgram(t).Simulate("nope", parseCase(t, bug)); err == nil || !strings.Contains(err.Error(), `unknown workflow "nope"`) {
		t.Errorf("error = %v", err)
	}
}

func TestParseCaseRejects(t *testing.T) {
	for doc, want := range map[string]string{
		"groups: [a]\n": "1: error: either event or inputs",
		"event: { type: ticket.assigned }\ninputs: {}\n":         "1: error: either event or inputs",
		"event: { type: x }\n":                                   `1: error: unknown event "x"`,
		"event: { type: ticket.status_changed, too: Done }\n":    `1: error: unknown field "too"`,
		"inputs: {}\nticket: { titel: x }\n":                     `2: error: unknown field "titel"`,
		"inputs: {}\nresults: []\n":                              "2: error: must be a mapping",
		"inputs: {}\nevents: { a: [{ type: pr.nope }] }\n":       `2: error: unknown event "pr.nope"`,
		"inputs: {}\nevents: { a: [{ type: timeout, x: 1 }] }\n": `2: error: unknown field "x"`,
	} {
		_, ps := ParseCase("case.yaml", []byte(doc))
		wantProblems(t, ps, want)
	}
}

func TestSimulateForEach(t *testing.T) {
	doc := func(names ...string) string {
		var updates []string
		for _, n := range names {
			updates = append(updates, "{ name: "+n+", version: '1' }")
		}
		return "event: { type: cron }\nresults:\n  find: { updates: [" + strings.Join(updates, ", ") + "] }\n" +
			"  update/implement: { changedFiles: [go.mod] }\n  update/test: { passed: true }\n  update[b]/test: { passed: false }\n" +
			"  update/reviews: { quality: { passed: true }, security: { passed: true } }\n"
	}
	p := exampleProgram(t)
	tr := simulate(t, p, "deps", doc("a", "b"))
	got := strings.Join(paths(tr), " ")
	if tr.Outcome != "end" || !strings.Contains(got, "update[a]/openPr") || !strings.Contains(got, "update[b]/test") || strings.Contains(got, "update[b]/openPr") {
		t.Errorf("outcome %s (%s), %s", tr.Outcome, tr.Reason, got)
	}
	if last := tr.Steps[len(tr.Steps)-2]; last.Path != "update[b]" || !strings.Contains(last.Note, "ask") {
		t.Errorf("entry b = %+v", last)
	}
	if tr := simulate(t, p, "deps", doc()); tr.Outcome != "end" || len(tr.Steps) != 1 {
		t.Errorf("empty list: %+v", tr)
	}
	if _, err := p.Simulate("deps", parseCase(t, doc("a", "a"))); err == nil || !strings.Contains(err.Error(), `key "a" appears twice`) {
		t.Errorf("error = %v", err)
	}
}

func TestSimulateForEachMaxItems(t *testing.T) {
	p := program(t, map[string]string{
		"m": nightly + "start: a\nstages:\n  a: { workflow: s, forEach: '[\"x\", \"y\", \"z\"]', as: e, key: e, maxItems: 2, next: [{ if: size(results) == 2, to: end }, { else: fail }] }\n",
		"s": "start: a\nstages:\n  a: { action: pr.merge, next: [{ else: end }] }\n"})
	tr := simulate(t, p, "m", "event: { type: cron }\n")
	wantTrace(t, tr, "end", "a[x]/a", "a[y]/a", "a")
	if !strings.Contains(fmt.Sprint(tr.Steps), "left out by maxItems: z") {
		t.Errorf("steps = %+v", tr.Steps)
	}
}

func TestSimulateLimits(t *testing.T) {
	loop := func(activity string) string {
		return assigned + "repos: [{ repo: a/b }]\nstart: a\nstages:\n  a: { " + activity + ", next: [{ else: a, maxAttempts: 1000, onExhausted: end }] }\n"
	}
	doc := "event: { type: ticket.assigned }\ngroups: [a]\nticket: {}\n"
	tr := simulate(t, program(t, map[string]string{"m": loop("agent: dev, access: read, prompt: hi")}), "m", doc+"results: { a: { text: x } }\n")
	if tr.Outcome != "fail" || !strings.Contains(tr.Reason, "30 agent starts") || len(tr.Steps) != 30 {
		t.Errorf("outcome %s (%s), %d steps", tr.Outcome, tr.Reason, len(tr.Steps))
	}
	tr = simulate(t, program(t, map[string]string{"m": loop("action: ticket.set_status, with: { status: x }")}), "m", doc)
	if tr.Outcome != "fail" || !strings.Contains(tr.Reason, "200 stages") || len(tr.Steps) != 200 {
		t.Errorf("outcome %s (%s), %d steps", tr.Outcome, tr.Reason, len(tr.Steps))
	}
}

func TestSimulatePullRequests(t *testing.T) {
	p := exampleProgram(t)
	move := "event: { type: ticket.status_changed, from: Ready for Deploy, to: Test }\ngroups: [release]\nticket: { status: Test }\n"
	wantTrace(t, simulate(t, p, "deploy", move), "end", "merge")
	tr := simulate(t, p, "deploy", move+"results: { merge: { merged: false, reason: conflict } }\n")
	wantTrace(t, tr, "end", "merge", "back", "explain")
	if got := tr.Steps[2].Text; got != "Merge nicht möglich: conflict" {
		t.Errorf("comment = %q", got)
	}
	approved := "event: { type: pr.approved, allApproved: true }\nticket: { status: Code Review }\n"
	wantTrace(t, simulate(t, p, "approved", approved), "end", "move")
	tr = simulate(t, p, "approved", "event: { type: pr.approved, allApproved: true }\n")
	if tr.Outcome != "not started" {
		t.Errorf("without ticket: %+v", tr)
	}
	tr = simulate(t, p, "pr-comment", "event: { type: pr.commented, mentionsBot: true, text: rename it, file: a.go, line: 3 }\ngroups: [developers]\n"+
		"results: { fix: { text: done, changedFiles: [a.go] }, test: { passed: true } }\n")
	wantTrace(t, tr, "end", "fix", "test", "reply")
	if !strings.Contains(tr.Steps[0].Text, "Datei a.go, Zeile 3") {
		t.Errorf("prompt = %q", tr.Steps[0].Text)
	}
}

func TestSimulateSubWorkflow(t *testing.T) {
	p := exampleProgram(t)
	tr := simulate(t, p, "build", "inputs: { task: Fix it }\nticket: {}\nresults: { implement: { changedFiles: [] } }\n")
	wantTrace(t, tr, "fail", "implement")
	if _, err := p.Simulate("build", parseCase(t, "inputs: {}\n")); err == nil || !strings.Contains(err.Error(), "inputs: task: missing") {
		t.Errorf("error = %v", err)
	}
	// a result for the calling stage skips the called workflow
	doc := "event: { type: ticket.assigned }\ngroups: [developers]\nticket: { labels: [bug] }\nresults: { bug: { any: 1 } }\n"
	wantTrace(t, simulate(t, p, "main", doc), "end", "route", "bug")
}

func TestSimulateNoMatch(t *testing.T) {
	p := program(t, map[string]string{"m": assigned + "start: a\nstages:\n  a: { next: [{ if: ticket.title == 'x', to: end }] }\n"})
	tr := simulate(t, p, "m", "event: { type: ticket.assigned }\ngroups: [a]\nticket: {}\n")
	if tr.Outcome != "fail" || !strings.Contains(tr.Reason, "no condition matched") {
		t.Errorf("outcome %s (%s)", tr.Outcome, tr.Reason)
	}
}

func TestSimulateForEachKeyWithSlash(t *testing.T) {
	p := program(t, map[string]string{
		"m": nightly + "start: a\nstages:\n  a: { workflow: s, forEach: '[\"@types/node\", \"b\"]', as: e, key: e, maxItems: 9, next: [{ else: end }] }\n",
		"s": "start: a\nstages:\n  a: { action: pr.merge, next: [{ if: result.merged, to: end }, { else: fail }] }\n"})
	tr := simulate(t, p, "m", "event: { type: cron }\nresults:\n  a/a: { merged: true }\n  a[@types/node]/a: { merged: false }\n")
	if notes := fmt.Sprint(tr.Steps[1].Path, tr.Steps[1].Note, tr.Steps[3].Path, tr.Steps[3].Note); !strings.HasPrefix(notes, "a[@types/node]fail") || !strings.Contains(notes, "a[b]end") {
		t.Errorf("notes = %s", notes)
	}
}
