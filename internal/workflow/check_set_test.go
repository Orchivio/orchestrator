package workflow

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// checkFiles checks workflows given by name; apiVersion is added as line 1.
// The agent "dev" exists.
func checkFiles(t *testing.T, files map[string]string) (*Program, []Problem) {
	t.Helper()
	fsys := fstest.MapFS{"agents/dev.yaml": {Data: []byte("apiVersion: orchivio/v1\ninstructions: Do it.\n")}}
	for name, body := range files {
		fsys["workflows/"+name+".yaml"] = &fstest.MapFile{Data: []byte("apiVersion: orchivio/v1\n" + body)}
	}
	s, ps := Load(fsys)
	wantProblems(t, ps)
	return Check(s)
}

const (
	assigned  = "triggers: [{ event: ticket.assigned, allow: [a] }]\n"
	nightly   = "triggers: [{ cron: '0 3 * * 1' }]\n"
	setStatus = "start: a\nstages:\n  a: { action: ticket.set_status, with: { status: x }, next: [{ else: end }] }\n"
	needsCode = "start: a\nstages:\n  a: { agent: dev, access: read, prompt: hi, next: [{ else: end }] }\n"
)

func calls(name, extra string) string {
	return "start: a\nstages:\n  a: { workflow: " + name + extra + ", next: [{ else: end }] }\n"
}

func TestCheckExamples(t *testing.T) {
	p, ps := Check(loadExamples(t))
	if len(ps) != 1 || ps[0].File != "workflows/main.yaml" || ps[0].Severity != Warning ||
		!strings.Contains(ps[0].Message, "ticket.assigned") || !strings.Contains(ps[0].Message, "workflows/auto-repo.yaml") {
		t.Errorf("problems:\n%s", joinProblems(ps))
	}
	if p == nil {
		t.Error("no program")
	}
}

func TestCheckSet(t *testing.T) {
	anyone := "triggers: [{ event: ticket.assigned, allow: anyone }]\n"
	status := func(cond, allow string) string {
		return "triggers: [{ event: ticket.status_changed, " + cond + "allow: " + allow + " }]\n" + setStatus
	}
	cases := map[string]struct {
		files map[string]string
		want  []string
	}{
		"unknown workflow": {map[string]string{"m": assigned + calls("x", "")}, []string{`5: error: unknown workflow "x"`}},
		"inputs": {map[string]string{
			"m": assigned + calls("s", ", with: { n: x, z: 1 }"),
			"s": "inputs: { need: { type: string }, n: { type: integer }, opt: { type: string, default: d } }\n" + setStatus},
			[]string{`5: error: n must be integer, is string`, `5: error: need is missing in with`, `5: error: unknown field "z"`}},
		"call cycle": {map[string]string{"m": assigned + calls("b", ""), "b": calls("m", "")}, []string{`5: error: b → m → b`}},
		"self call":  {map[string]string{"m": assigned + calls("m", "")}, []string{`5: error: m → m`}},
		"called workflow reads event": {map[string]string{
			"m": assigned + calls("s", ""),
			"s": "triggers: [{ event: pr.commented, allow: [a] }]\nstart: a\nstages:\n  a: { action: pr.comment, with: { text: 'x ${{ event.text }}' }, next: [{ else: end }] }\n"},
			[]string{`5: error: workflow "s" reads event`}},
		"ticket across calls": {map[string]string{"m": nightly + calls("s", ""), "s": setStatus},
			[]string{`4: error: there may be none here; check ticket != null before (called by "m")`}},
		"ticket guard before call": {map[string]string{
			"m": nightly + "start: g\nstages:\n  g: { next: [{ if: ticket != null, to: a }, { else: end }] }\n  a: { workflow: s, next: [{ else: end }] }\n", "s": setStatus}, nil},
		"trigger guard":    {map[string]string{"m": "triggers: [{ event: pr.approved, if: ticket != null, allow: [a] }]\n" + setStatus}, nil},
		"no trigger guard": {map[string]string{"m": "triggers: [{ event: pr.approved, allow: [a] }]\n" + setStatus}, []string{`5: error: ticket.set_status needs a ticket`}},
		"anyone with agent below": {map[string]string{"m": anyone + "repos: [{ repo: a/b }]\n" + calls("s", ""), "s": calls("u", ""), "u": needsCode},
			[]string{`2: error: allow: anyone is not possible, workflow "u" stage "a"`}},
		"anyone with merge": {map[string]string{"m": anyone + "start: a\nstages:\n  a: { action: pr.merge, next: [{ else: end }] }\n"},
			[]string{`2: error: allow: anyone is not possible`}},
		"anyone harmless": {map[string]string{"m": anyone + setStatus}, nil},
		"anyone may wake a caller with agent": {map[string]string{
			"m": assigned + "repos: [{ repo: a/b }]\nstart: a\nstages:\n  a: { workflow: s, next: [{ else: b }] }\n  b: { agent: dev, access: read, prompt: hi, next: [{ else: end }] }\n",
			"s": "start: a\nstages:\n  a: { waitFor: [{ event: ticket.commented, allow: anyone, to: end }], timeout: 1d, onTimeout: end }\n"},
			[]string{`4: error: allow: anyone is not possible, workflow "m" stage "b"`}},
		"shadowed without if":  {map[string]string{"a": status("", "[x, y]"), "b": status("if: 'true', ", "[y]")}, []string{`2: warning: workflows/a.yaml:2`}},
		"shadowed by same if":  {map[string]string{"a": status("if: 'true', ", "anyone"), "b": status("if: 'true', ", "[y]")}, []string{`2: warning: workflows/a.yaml:2`}},
		"different ifs":        {map[string]string{"a": status("if: event.to == 'a', ", "[y]"), "b": status("if: event.to == 'b', ", "[y]")}, nil},
		"different groups":     {map[string]string{"a": status("", "[x]"), "b": status("", "[y]")}, nil},
		"anyone after a group": {map[string]string{"a": status("", "[x]"), "b": status("", "anyone")}, nil},
		"never started":        {map[string]string{"a": setStatus}, []string{`1: warning: never started`}},
		"no repos":             {map[string]string{"m": assigned + needsCode}, []string{`5: warning: stage "a" needs repos unless the project has exactly one`}},
		"no repos below":       {map[string]string{"m": assigned + calls("s", ""), "s": needsCode}, []string{`4: warning: stage "a" needs repos`}},
		"repos on call":        {map[string]string{"m": assigned + calls("s", ", repos: acme/web"), "s": needsCode}, nil},
		"repos of the pr":      {map[string]string{"m": "triggers: [{ event: pr.commented, allow: [a] }]\n" + needsCode}, nil},
		"all repos":            {map[string]string{"m": assigned + strings.Replace(needsCode, "prompt: hi", "prompt: hi, repos: all", 1)}, nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p, ps := checkFiles(t, c.files)
			wantProblems(t, ps, c.want...)
			if (p == nil) != HasErrors(ps) {
				t.Errorf("program = %v", p)
			}
		})
	}
}

func TestCheckCallDepth(t *testing.T) {
	chain := func(calledLevels int) map[string]string {
		files := map[string]string{"w0": assigned + calls("w1", "")}
		for i := 1; i < calledLevels; i++ {
			files[fmt.Sprint("w", i)] = calls(fmt.Sprint("w", i+1), "")
		}
		files[fmt.Sprint("w", calledLevels)] = setStatus
		return files
	}
	_, ps := checkFiles(t, chain(5))
	wantProblems(t, ps)
	_, ps = checkFiles(t, chain(6))
	wantProblems(t, ps, "4: error: more than 5 levels")
}

func TestCheckReportsEveryWorkflow(t *testing.T) {
	_, ps := checkFiles(t, map[string]string{
		"a": assigned + "start: x\nstages:\n  a: { action: pr.merge, next: [{ else: end }] }\n",
		"b": nightly + strings.Replace(setStatus, "status: x", "status: '${{ ticket.nope }}'", 1)})
	wantProblems(t, ps, `3: error: unknown stage "x"`, `5: error: ticket.set_status needs a ticket`, `5: error: undefined field 'nope'`)
}
