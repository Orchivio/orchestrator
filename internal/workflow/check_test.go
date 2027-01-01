package workflow

import (
	"strings"
	"testing"
)

func testSet(t *testing.T, w *Workflow) *Set {
	t.Helper()
	return &Set{Workflows: map[string]*Workflow{w.Name: w}, Agents: map[string]*Agent{"dev": {Name: "dev"}}}
}

func TestCheckStructure(t *testing.T) {
	const agent = "agent: dev, access: read, prompt: hi"
	stages := func(s string) string { return head + s }
	trigger := func(s string) string {
		return "apiVersion: orchivio/v1\ntriggers:\n  - { " + s + " }\nstart: a\nstages:\n  a: { action: pr.open, next: [{ else: end }] }\n"
	}
	end := ", next: [{ else: end }] }\n"
	cases := map[string]struct {
		doc  string
		want []string
	}{
		"unknown start":        {strings.Replace(stages("  b: { action: pr.open"+end), "start: a", "start: x", 1), []string{`2: error: unknown stage "x"`}},
		"unknown target":       {stages("  a: { action: pr.open, next: [{ else: x }] }\n"), []string{`4: error: unknown stage "x"`}},
		"fixed start":          {strings.Replace(stages("  a: { action: pr.open"+end), "start: a", "start: end", 1), []string{`2: error: unknown stage "end"`}},
		"unknown agent":        {stages("  a: { agent: bob, access: read, prompt: hi" + end), []string{`4: error: unknown agent "bob"`}},
		"unknown event":        {trigger("event: ticket.moved, allow: [a]"), []string{`3: error: unknown event "ticket.moved"`}},
		"plugin action":        {stages("  a: { action: jira.transition" + end), []string{`4: error: actions of plugins are not supported yet`}},
		"unknown action":       {stages("  a: { action: pr.close" + end), []string{`4: error: unknown action "pr.close"`}},
		"unbounded cycle":      {stages("  a: { action: pr.open, next: [{ else: b }] }\n  b: { action: pr.open, next: [{ else: a }] }\n"), []string{`5: error: a → b → a`}},
		"self cycle":           {stages("  a: { action: pr.open, next: [{ else: a }] }\n"), []string{`4: error: a → a`}},
		"bounded cycle":        {stages("  a: { action: pr.open, next: [{ else: b }] }\n  b: { action: pr.open, next: [{ else: a, maxAttempts: 2, onExhausted: ask }] }\n"), nil},
		"cycle by onExhausted": {stages("  a: { action: pr.open, next: [{ else: a, maxAttempts: 2, onExhausted: a }] }\n"), []string{`4: error: a → a`}},
		"no onExhausted":       {stages("  a: { action: pr.open, next: [{ else: a, maxAttempts: 2 }] }\n"), []string{`4: error: maxAttempts needs onExhausted`}},
		"no maxAttempts":       {stages("  a: { action: pr.open, next: [{ else: end, onExhausted: ask }] }\n"), []string{`4: error: onExhausted needs maxAttempts`}},
		"unreachable":          {stages("  a: { action: pr.open" + end + "  b: { action: pr.open" + end), []string{`5: error: stage "b" is unreachable`}},
		"no else":              {stages("  a: { action: pr.open, next: [{ if: 'true', to: end }] }\n"), []string{`4: warning: has no else`}},
		"no next":              {stages("  a: { action: pr.open }\n"), []string{`4: error: next is required`}},
		"else not last":        {stages("  a: { action: pr.open, next: [{ else: end }, { if: 'true', to: end }] }\n"), []string{`4: error: else must be the last entry`}},
		"wait with next":       {stages("  a: { waitFor: [{ event: pr.approved, to: end }], timeout: 1d, onTimeout: fail" + end), []string{`4: error: waitFor and next`}},
		"wait forever":         {stages("  a: { waitFor: [{ event: pr.approved, to: end }] }\n"), []string{`4: warning: waits without a time limit`}},
		"no onTimeout":         {stages("  a: { waitFor: [{ event: pr.approved, to: end }], timeout: 1d }\n"), []string{`4: error: timeout and onTimeout`}},
		"wait unknown event":   {stages("  a: { waitFor: [{ event: x.y, to: end }], timeout: 1d, onTimeout: fail }\n"), []string{`4: error: unknown event "x.y"`}},
		"no allow":             {trigger("event: ticket.assigned"), []string{`3: error: allow is required`}},
		"cron":                 {trigger("cron: '0 3 * * 1', timezone: Europe/Berlin"), nil},
		"cron with allow":      {trigger("cron: '0 3 * * 1', allow: [a]"), []string{`3: error: cron has no person`}},
		"cron with if":         {trigger("cron: '0 3 * * 1', if: 'true'"), []string{`3: error: if needs event`}},
		"cron range":           {trigger("cron: '61 * * * *'"), []string{`3: error: invalid cron`}},
		"cron descriptor":      {trigger("cron: '@daily'"), []string{`3: error: invalid cron`}},
		"cron with zone":       {trigger("cron: 'CRON_TZ=UTC 0 3 * * 1'"), []string{`3: error: invalid cron`}},
		"cron event":           {trigger("event: cron, allow: [a]"), []string{`3: error: unknown event "cron"`}},
		"timezone":             {trigger("cron: '0 3 * * 1', timezone: Mars/Base"), []string{`3: error: unknown timezone "Mars/Base"`}},
		"timezone local":       {trigger("cron: '0 3 * * 1', timezone: Local"), []string{`3: error: unknown timezone "Local"`}},
		"parallel writes":      {stages("  a: { parallel: { x: { agent: dev, access: write, prompt: hi }, y: { " + agent + " } }" + end), []string{`4: error: must not write`}},
		"parallel single":      {stages("  a: { parallel: { x: { " + agent + " } }" + end), []string{`4: error: at least two branches`}},
		"parallel agent":       {stages("  a: { parallel: { x: { agent: bob, access: read, prompt: hi }, y: { " + agent + " } }" + end), []string{`4: error: unknown agent "bob"`}},
		"run both":             {stages("  a: { run: { use: x, commands: [ls] }" + end), []string{`4: error: either use or commands`}},
		"run neither":          {stages("  a: { run: { image: x }" + end), []string{`4: error: either use or commands`}},
		"template in command":  {stages("  a: { run: { commands: ['echo ${{ ticket.title }}'] }" + end), []string{`4: error: pass the value via env`}},
		"template in image":    {stages("  a: { run: { image: 'x-${{ ticket.title }}', use: x }" + end), []string{`4: error: not supported for image`}},
		"with and commands":    {stages("  a: { run: { commands: [ls], with: { x: a } }" + end), []string{`4: error: with needs use`}},
		"env and use":          {stages("  a: { run: { use: x, env: { x: a } }" + end), []string{`4: error: env needs commands`}},
		"check and result":     {stages("  a: { agent: dev, access: read, check: true, result: { x: { type: string } }" + end), []string{`4: error: check and result`}},
		"reserved result":      {stages("  a: { " + agent + ", result: { text: { type: string }, changedFiles: { type: string } }" + end), []string{`4: error: result field "changedFiles" is reserved`, `4: error: result field "text" is reserved`}},
		"all repos":            {stages("  a: { agent: dev, access: none, prompt: hi, repos: all" + end), []string{`4: error: repos: all needs access: read`}},
		"some repos":           {stages("  a: { agent: dev, access: read, prompt: hi, repos: acme/web" + end), []string{`4: error: repos of an agent can only be "all"`}},
		"forEach without key":  {stages("  a: { workflow: x, forEach: '[1]', as: e, maxItems: 3" + end), []string{`4: error: forEach needs as, key and maxItems`}},
		"forEach without max":  {stages("  a: { workflow: x, forEach: '[1]', as: e, key: e" + end), []string{`4: error: forEach needs as, key and maxItems`}},
		"forEach taken name":   {stages("  a: { workflow: x, forEach: '[1]', as: event, key: event, maxItems: 3" + end), []string{`4: error: name "event" is taken`}},
		"forEach bad name":     {stages("  a: { workflow: x, forEach: '[1]', as: a-b, key: x, maxItems: 3" + end), []string{`4: error: invalid name "a-b"`}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := mustParse(t, c.doc)
			ps := checkStructure(testSet(t, w), w)
			sortProblems(ps)
			wantProblems(t, ps, c.want...)
		})
	}
}

func TestExamplesHaveNoStructureProblems(t *testing.T) {
	s := loadExamples(t)
	for _, name := range sortedKeys(s.Workflows) {
		wantProblems(t, checkStructure(s, s.Workflows[name]))
	}
}
