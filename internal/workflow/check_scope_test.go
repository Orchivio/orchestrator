package workflow

import "testing"

const onAssigned = "apiVersion: orchivio/v1\ntriggers: [{ event: ticket.assigned, allow: [a] }]\nstart: a\nstages:\n" // stages from line 5

func scopeProblems(t *testing.T, doc string, ticket bool) []Problem {
	t.Helper()
	w := mustParse(t, doc)
	s := testSet(t, w)
	for _, p := range checkStructure(s, w) {
		if p.Severity == Error {
			t.Fatalf("test workflow is broken: %s", p)
		}
	}
	_, ps := checkScopes(s, w, ticket)
	sortProblems(ps)
	return ps
}

func TestScope(t *testing.T) {
	const (
		done  = "    next: [{ else: end }]\n"
		sized = "    agent: dev\n    access: none\n    result: { size: { type: string, enum: [s, l] } }\n"
	)
	cases := map[string]struct {
		doc      string
		noTicket bool
		want     []string
	}{
		"typo in result": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next:\n      - { if: result.sise == 's', to: end }\n      - else: end\n",
			want: []string{"11: error: undefined field 'sise'"}},
		"typo in inputs": {doc: onAssigned + "  a:\n" + sized + "    prompt: x ${{ inputs.tsk }}\n" + done,
			want: []string{"9: error: undefined field 'tsk'"}},
		"typo in stages": {doc: onAssigned + "  a:\n" + sized + "    prompt: x ${{ stages.pln.result.x }}\n" + done,
			want: []string{"9: error: undefined field 'pln'"}},
		"line in block prompt": {doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: |\n      one\n      two\n      ${{ ticket.nope }}\n" + done,
			want: []string{"11: error: undefined field 'nope'"}},
		"condition is not bool": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next:\n      - { if: result.size, to: end }\n      - else: end\n",
			want: []string{"11: error: must be true or false, is string"}},
		"own result in next, previous in prompt": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next: [{ else: b }]\n" +
			"  b:\n    agent: dev\n    access: none\n    prompt: ${{ result.size }}\n    result: { n: { type: integer } }\n    next: [{ if: result.n > 1, to: end }, { else: end }]\n"},
		"no previous result": {doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: ${{ result.text }}\n" + done,
			want: []string{"8: error: result is not set"}},
		"result through a branch stage": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next: [{ else: b }]\n  b:\n    next: [{ if: result.size == 's', to: c }, { else: end }]\n" +
			"  c:\n    action: ticket.comment\n    with: { text: '${{ result.size }}' }\n" + done},
		"different previous results": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next: [{ if: result.size == 's', to: b }, { else: c }]\n" +
			"  b:\n    action: pr.open\n    next: [{ else: c }]\n  c:\n    action: ticket.comment\n    with: { text: '${{ result.size }}' }\n" + done,
			want: []string{"16: error: use stages.<name>.result"}},
		"stage may be missing": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next: [{ if: result.size == 's', to: b }, { else: c }]\n" +
			"  b:\n    action: pr.open\n    next: [{ else: c }]\n  c:\n    action: ticket.comment\n    with:\n      text: x ${{ stages.b.result.urls }}\n" + done,
			want: []string{"17: warning: stage \"b\" may not have run, add ??"}},
		"missing stage covered": {doc: onAssigned + "  a:\n" + sized + "    prompt: hi\n    next: [{ if: result.size == 's', to: b }, { else: c }]\n" +
			"  b:\n    action: pr.open\n    next: [{ else: c }]\n  c:\n    action: ticket.comment\n    with: { text: 'x ${{ stages.b.result.urls ?? [] }}' }\n" + done},
		"stage never before": {doc: onAssigned + "  a:\n    action: ticket.comment\n    with: { text: 'x ${{ stages.b.result.urls }}' }\n    next: [{ else: b }]\n  b:\n    action: pr.open\n" + done,
			want: []string{"7: error: stage \"b\" never runs before"}},
		"feedback is always there": {doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: x ${{ input.feedback }}\n" + done},
		"unknown input": {doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: x ${{ input.foo }}\n" + done,
			want: []string{"8: error: undefined field 'foo'"}},
		"input from an edge": {doc: onAssigned + "  a:\n    action: pr.open\n    next: [{ else: b, with: { n: 3, l: '${{ result.urls }}' } }]\n" +
			"  b:\n    next: [{ if: input.n > 2 && size(input.l) > 0, to: end }, { else: end }]\n"},
		"ticket may be null": {noTicket: true, doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: x ${{ ticket.title }}\n" + done,
			want: []string{"8: error: ticket may be missing here"}},
		"ticket guarded in place": {noTicket: true, doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: \"x ${{ ticket != null ? ticket.title : '' }} ${{ ticket.title ?? '' }}\"\n" +
			"    next: [{ if: ticket != null && ticket.status == 'x', to: end }, { if: ticket == null || ticket.status == 'x', to: end }, { else: end }]\n"},
		"ticket ternary wrong way": {noTicket: true, doc: onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: \"x ${{ ticket == null ? ticket.title : '' }}\"\n" + done,
			want: []string{"8: error: ticket may be missing here"}},
		"ticket behind guard":      {noTicket: true, doc: onAssigned + "  a:\n    next: [{ if: ticket != null, to: b }, { else: end }]\n  b:\n    action: ticket.set_status\n    with: { status: '${{ ticket.status }}' }\n" + done},
		"ticket behind null check": {noTicket: true, doc: onAssigned + "  a:\n    next: [{ if: ticket == null, to: end }, { else: b }]\n  b:\n    action: ticket.set_status\n    with: { status: x }\n" + done},
		"ticket behind else": {noTicket: true, doc: onAssigned + "  a:\n    next: [{ if: ticket != null, to: end }, { else: b }]\n  b:\n    action: ticket.set_status\n    with: { status: x }\n" + done,
			want: []string{"8: error: ticket.set_status needs a ticket"}},
		"ticket after ticket event": {noTicket: true, doc: onAssigned + "  a:\n    waitFor: [{ event: ticket.assigned, if: ticket.status == 'x', to: b }]\n    timeout: 1d\n    onTimeout: end\n  b:\n    action: ticket.set_status\n    with: { status: x }\n" + done},
		"shared event fields": {doc: "apiVersion: orchivio/v1\ntriggers: [{ event: pr.commented, allow: [a] }, { event: pr.approved, allow: [a] }]\nstart: a\nstages:\n" +
			"  a:\n    action: pr.comment\n    with: { text: 'x ${{ event.branch }} ${{ event.text }}' }\n" + done,
			want: []string{"7: error: undefined field 'text'"}},
		"event without trigger": {doc: head + "  a:\n    action: pr.comment\n    with: { text: 'x ${{ event.branch }}' }\n" + done,
			want: []string{"6: error: event is only known in workflows with triggers, pass it via with"}},
		"event of waitFor": {doc: onAssigned + "  a:\n    waitFor: [{ event: ticket.commented, if: event.command == 'go' && event.to == 'x', to: end }]\n    timeout: 1d\n    onTimeout: end\n",
			want: []string{"6: error: undefined field 'to'"}},
		"trigger condition": {doc: "apiVersion: orchivio/v1\ntriggers:\n  - event: pr.approved\n    if: ticket.status == 'x'\n    allow: [a]\nstart: a\nstages:\n  a:\n    action: pr.open\n" + done,
			want: []string{"4: error: ticket may be missing here"}},
		"trigger sees no stages": {doc: "apiVersion: orchivio/v1\ntriggers:\n  - event: pr.approved\n    if: size(stages) > 0\n    allow: [a]\nstart: a\nstages:\n  a:\n    action: pr.open\n" + done,
			want: []string{"4: error: undeclared reference to 'stages'"}},
		"repo rule": {doc: "apiVersion: orchivio/v1\ninputs: { x: { type: string } }\nrepos:\n  - { repo: a/b, if: inputs.x == 'x' && ticket.nope == '' }\nstart: a\nstages:\n  a:\n    action: pr.open\n" + done,
			want: []string{"4: error: undefined field 'nope'"}},
		"action fields": {doc: onAssigned + "  a:\n    action: ticket.comment\n    with:\n      txt: hi\n" + done,
			want: []string{"6: error: text is missing", "8: error: unknown field \"txt\""}},
		"action field type": {doc: onAssigned + "  a:\n    action: pr.merge\n    with:\n      onlyOrchivio: '${{ ticket.title }}'\n" + done,
			want: []string{"8: error: onlyOrchivio must be boolean, is string"}},
		"action literal type": {doc: onAssigned + "  a:\n    action: ticket.set_status\n    with:\n      status: 3\n" + done,
			want: []string{"8: error: status must be string, is int"}},
		"container result": {doc: onAssigned + "  a:\n    run: { commands: [ls], env: { T: '${{ ticket.title }}' } }\n    next: [{ if: result.passed && result.exitCode == 0 && result.data.coverage > 80.0, to: end }, { else: end }]\n"},
		"parallel common fields": {doc: onAssigned + "  a:\n    parallel:\n      x: { agent: dev, access: read, check: true }\n      y: { run: { commands: [ls] } }\n" +
			"    next: [{ if: 'results.all(r, r.passed && r.name != \"\")', to: end }, { if: 'results[0].output == \"\"', to: end }, { else: end }]\n",
			want: []string{"9: error: undefined field 'output'"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			wantProblems(t, scopeProblems(t, c.doc, !c.noTicket), c.want...)
		})
	}
}

func TestScopeForEach(t *testing.T) {
	doc := func(list, key, with string) string {
		return onAssigned + "  a:\n    agent: dev\n    access: none\n    prompt: hi\n    result: { l: { type: array, items: { name: { type: string }, n: { type: integer } } } }\n    next: [{ else: b }]\n" +
			"  b:\n    forEach: " + list + "\n    as: e\n    key: " + key + "\n    maxItems: 3\n    workflow: x\n    with: { name: \"${{ " + with + " }}\" }\n    next: [{ if: size(results) > 1, to: end }, { else: end }]\n"
	}
	for name, c := range map[string]struct {
		doc  string
		want []string
	}{
		"ok":         {doc("result.l", "e.name", "e.name"), nil},
		"not a list": {doc("result.text", "e.name", "e.name"), []string{"12: error: must be a list, is string"}},
		"int key":    {doc("result.l", "e.n", "e.name"), []string{"14: error: must be string, is int"}},
		"typo":       {doc("result.l", "e.name", "e.nme"), []string{"17: error: undefined field 'nme'"}},
	} {
		t.Run(name, func(t *testing.T) {
			// The workflow calls itself; only its scopes are checked here.
			w := mustParse(t, c.doc)
			w.Inputs = map[string]*Schema{"name": {Type: "string", Required: true}}
			_, ps := checkScopes(testSet(t, w), w, true)
			sortProblems(ps)
			wantProblems(t, ps, c.want...)
		})
	}
}

func TestExamplesHaveNoScopeProblems(t *testing.T) {
	s := loadExamples(t)
	for _, name := range sortedKeys(s.Workflows) {
		_, ps := checkScopes(s, s.Workflows[name], true)
		wantProblems(t, ps)
	}
}
