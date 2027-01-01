package workflow

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const head = "apiVersion: orchivio/v1\nstart: a\nstages:\n" // three lines

// wantProblems checks count, line and message part of each problem; an entry
// reads "<line>: <severity>: <part of the message>".
func wantProblems(t *testing.T, got []Problem, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d problems, want %d:\n%s", len(got), len(want), joinProblems(got))
	}
	for i, w := range want {
		part := strings.SplitN(w, ": ", 3)
		if fmt.Sprint(got[i].Line) != part[0] || got[i].Severity.String() != part[1] || !strings.Contains(got[i].Message, part[2]) {
			t.Errorf("problem %d = %q, want %q", i, got[i], w)
		}
	}
}

func joinProblems(ps []Problem) string {
	var b strings.Builder
	for _, p := range ps {
		b.WriteString(p.String() + "\n")
	}
	return b.String()
}

func TestParseReportsAllProblems(t *testing.T) {
	_, ps := ParseWorkflow("workflows/x.yaml", []byte(head+`  a:
    agent: dev
    promt: hi
    access: none
    prompt: hi
    nxt: []
`))
	wantProblems(t, ps, `6: error: unknown field "promt"`, `9: error: unknown field "nxt"`)
	if got := ps[0].String(); got != `workflows/x.yaml:6: error: unknown field "promt"` {
		t.Errorf("String() = %q", got)
	}
}

func TestParseRejects(t *testing.T) {
	stage := func(body string) string { return head + "  a:\n" + body }
	agent := "    agent: dev\n    access: read\n    prompt: hi\n"
	cases := map[string]struct{ doc, want string }{
		"missing apiVersion":     {"start: a\nstages:\n  a: {}\n", `1: error: apiVersion must be "orchivio/v1"`},
		"other apiVersion":       {"apiVersion: v2\nstart: a\nstages:\n  a: {}\n", `1: error: apiVersion must be "orchivio/v1"`},
		"missing start":          {"apiVersion: orchivio/v1\nstages:\n  a: {}\n", `1: error: start is required`},
		"missing stages":         {"apiVersion: orchivio/v1\nstart: a\n", `1: error: stages is required`},
		"duplicate stage":        {head + "  a: {}\n  a: {}\n", `5: error: duplicate field "a"`},
		"two activities":         {stage(agent + "    action: pr.open\n"), `4: error: only one of`},
		"forEach alone":          {stage("    forEach: result.x\n"), `5: error: forEach needs workflow`},
		"if and else":            {stage("    next: [{ if: 'true', to: end, else: end }]\n"), `5: error: either if and to, or else`},
		"if without to":          {stage("    next: [{ if: 'true' }]\n"), `5: error: either if and to, or else`},
		"bad access":             {stage("    agent: dev\n    access: rw\n    prompt: hi\n"), `6: error: access must be none, read or write`},
		"missing prompt":         {stage("    agent: dev\n    access: read\n"), `5: error: prompt is required`},
		"bad timeout":            {stage("    run: { commands: [ls], timeout: 20x }\n"), `5: error: invalid duration "20x"`},
		"allow everyone":         {"apiVersion: orchivio/v1\ntriggers:\n  - event: ticket.assigned\n    allow: everyone\nstart: a\nstages:\n  a: {}\n", `4: error: allow must be a list of groups or "anyone"`},
		"empty allow":            {"apiVersion: orchivio/v1\ntriggers:\n  - event: ticket.assigned\n    allow: []\nstart: a\nstages:\n  a: {}\n", `4: error: allow must be a list of groups or "anyone"`},
		"schema type":            {"apiVersion: orchivio/v1\ninputs:\n  x: { type: text }\nstart: a\nstages:\n  a: {}\n", `3: error: unknown type "text"`},
		"array without items":    {"apiVersion: orchivio/v1\ninputs:\n  x: { type: array }\nstart: a\nstages:\n  a: {}\n", `3: error: array needs items`},
		"enum on integer":        {"apiVersion: orchivio/v1\ninputs:\n  x: { type: integer, enum: [a] }\nstart: a\nstages:\n  a: {}\n", `3: error: enum needs type string`},
		"stage with dash":        {head + "  my-stage: {}\n", `4: error: invalid name "my-stage"`},
		"stage end":              {head + "  end: {}\n", `4: error: name "end" is reserved`},
		"stage in":               {head + "  in: {}\n", `4: error: name "in" is reserved`},
		"empty file":             {"", `1: error: file is empty`},
		"only comment":           {"# nothing\n", `1: error: file is empty`},
		"two documents":          {stage(agent) + "---\na: b\n", `1: error: only one YAML document`},
		"anchor":                 {head + "  a: &x {}\n", `4: error: anchors and aliases are not supported`},
		"syntax":                 {"a: [\n", `1: error: `},
		"list instead of map":    {"- a\n", `1: error: must be a mapping`},
		"maxAttempts zero":       {stage("    next: [{ else: a, maxAttempts: 0, onExhausted: fail }]\n"), `5: error: must be a whole number of at least 1`},
		"empty commands":         {stage("    run: { commands: [] }\n"), `5: error: commands must not be empty`},
		"wait entry without to":  {stage("    waitFor: [{ event: ticket.commented }]\n"), `5: error: to is required`},
		"trigger without event":  {"apiVersion: orchivio/v1\ntriggers:\n  - allow: [a]\nstart: a\nstages:\n  a: {}\n", `3: error: either event or cron`},
		"repo rule without repo": {"apiVersion: orchivio/v1\nrepos:\n  - if: 'true'\nstart: a\nstages:\n  a: {}\n", `3: error: either repo or else`},
		"stray agent field":      {stage("    action: pr.open\n    access: read\n"), `6: error: access needs agent`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, ps := ParseWorkflow("workflows/x.yaml", []byte(c.doc))
			wantProblems(t, ps, c.want)
		})
	}
}

func mustParse(t *testing.T, doc string) *Workflow {
	t.Helper()
	w, ps := ParseWorkflow("workflows/x.yaml", []byte(doc))
	wantProblems(t, ps)
	return w
}

func TestParseTimeout(t *testing.T) {
	for in, want := range map[string]time.Duration{"14d": 336 * time.Hour, "20m": 20 * time.Minute, "1h30m": 90 * time.Minute} {
		w := mustParse(t, head+"  a:\n    run: { commands: [ls], timeout: "+in+" }\n")
		if got := w.Stages["a"].Run.Timeout; got != want {
			t.Errorf("%s = %v, want %v", in, got, want)
		}
	}
	for _, in := range []string{"0m", "-1h", "20", "999999999d"} {
		_, ps := ParseWorkflow("x", []byte(head+"  a:\n    run: { commands: [ls], timeout: "+in+" }\n"))
		wantProblems(t, ps, "5: error: invalid duration")
	}
}

func TestParseSchemaItems(t *testing.T) {
	w := mustParse(t, head+`  a:
    agent: dev
    access: none
    prompt: hi
    result:
      repos: { type: array, items: { type: repo } }
      updates: { type: array, items: { name: { type: string }, type: { type: string } } }
`)
	res := w.Stages["a"].Agent.Result
	if got := res["repos"].Items.Type; got != "repo" {
		t.Errorf("repos items = %q", got)
	}
	items := res["updates"].Items
	if items.Type != "object" || items.Fields["name"].Type != "string" || items.Fields["type"].Type != "string" {
		t.Errorf("updates items = %+v", items)
	}
}

func TestParseBlockScalarLine(t *testing.T) {
	w := mustParse(t, head+"  a:\n    agent: dev\n    access: none\n    prompt: |\n      one\n      two\n")
	if p := w.Stages["a"].Agent.Prompt; p.Line != 8 || p.Value != "one\ntwo\n" {
		t.Errorf("prompt = %+v", p)
	}
}

func TestParseKeepsLiteralTypes(t *testing.T) {
	w := mustParse(t, head+"  a:\n    action: pr.merge\n    with: { onlyOrchivio: true, n: 3, s: x }\n")
	with := w.Stages["a"].Action.With
	if with["onlyOrchivio"].Literal != true || with["n"].Literal != int64(3) || with["s"].Text.Value != "x" {
		t.Errorf("with = %+v", with)
	}
}

func TestParseAgent(t *testing.T) {
	a, ps := ParseAgent("agents/dev.yaml", []byte(`apiVersion: orchivio/v1
description: Writes code
model: opus
access: read
skills: [java-style, tests]
mcp:
  sonar: { tools: [search_issues, get_rule] }
  docs: { tools: all }
instructions: |
  Do it.
`))
	wantProblems(t, ps)
	want := &Agent{Name: "dev", File: "agents/dev.yaml", Description: "Writes code", Model: "opus", Access: Text{"read", 4},
		Skills:       []Text{{"java-style", 5}, {"tests", 5}},
		MCP:          map[string]MCPServer{"sonar": {Tools: []string{"search_issues", "get_rule"}}, "docs": {AllTools: true}},
		Instructions: "Do it.\n"}
	if !reflect.DeepEqual(a, want) {
		t.Errorf("agent = %+v", a)
	}
	const min = "apiVersion: orchivio/v1\ninstructions: Do it.\n"
	if _, ps = ParseAgent("agents/dev.yaml", []byte(min)); len(ps) != 0 {
		t.Errorf("minimal agent: %v", ps)
	}
	for doc, want := range map[string]string{
		min + "modle: x\n":                               `3: error: unknown field "modle"`,
		min + "access: rw\n":                             `3: error: access must be none, read or write`,
		min + "skills: [a, a]\n":                         `3: error: skill "a" is listed twice`,
		min + "mcp: { sonar: {} }\n":                     `3: error: tools is required`,
		min + "mcp: { sonar: { tools: [] } }\n":          `3: error: tools must be a list of tools or "all"`,
		min + "mcp: { sonar: { tools: any } }\n":         `3: error: tools must be a list of tools or "all"`,
		min + "mcp: { sonar: { url: x, tools: all } }\n": `3: error: unknown field "url"`,
		"instructions: hi\n":                             `1: error: apiVersion must be`,
		"apiVersion: orchivio/v1\n":                      `1: error: instructions is required`,
		"Do it.\n":                                       `1: error: must be a mapping`,
	} {
		a, ps = ParseAgent("agents/dev.yaml", []byte(doc))
		wantProblems(t, ps, want)
		if !a.broken {
			t.Errorf("%q: not marked as broken", doc)
		}
	}
}
