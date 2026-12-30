package workflow

import (
	"strings"
	"testing"
	"testing/fstest"
)

// YAML reads an unquoted ! as a tag and would drop the negation silently.
func TestUnquotedNegationIsRejected(t *testing.T) {
	for _, cond := range []string{`! result.passed`, `!result.passed`, `!("bug" in ticket.labels)`, `! ("bug" in ticket.labels)`, `!!str x`} {
		_, ps := ParseWorkflow("x", []byte(onAssigned+"  a:\n    next:\n      - if: "+cond+"\n        to: end\n      - else: fail\n"))
		if len(ps) != 1 || ps[0].Line != 7 || !strings.Contains(ps[0].Message, "quote values that start with !") {
			t.Errorf("%s: %s", cond, joinProblems(ps))
		}
	}
	if _, ps := ParseWorkflow("x", []byte(onAssigned+"  a: { next: [{ if: 'ü' , to: end }, { if: ! result.ü, to: end }, { else: fail }] }\n")); len(ps) != 1 {
		t.Errorf("flow style: %s", joinProblems(ps))
	}
	mustParse(t, onAssigned+"  a:\n    agent: dev\n    access: none\n    prompt: |\n      !a\n      ! b\n    next: [{ else: end }]\n")
	mustParse(t, onAssigned+"  a:\n    next: [{ if: '!result.passed', to: end }, { else: fail }]\n")
}

func TestTemplateReportsEveryExpression(t *testing.T) {
	ps := scopeProblems(t, onAssigned+"  a:\n    agent: dev\n    access: none\n    prompt: |\n      ${{ ticket.titel }}\n      ${{ ticket.staus }} ${{ nosuch }}\n      ${{ ticket\n    next: [{ else: end }]\n", true)
	wantProblems(t, ps, "9: error: undefined field 'titel'", "10: error: undeclared reference to 'nosuch'", "10: error: undefined field 'staus'", "11: error: unclosed")
}

func TestCheckReportsStructureAndExpressions(t *testing.T) {
	_, ps := checkFiles(t, map[string]string{"m": assigned + "start: a\nstages:\n  a: { action: pr.merge, next: [{ if: result.mergd, to: end }, { else: nowhere, with: { x: y } }] }\n" +
		"  b: { action: ticket.comment, with: { text: '${{ result.merged }} ${{ input.x }} ${{ stages.a.result.nope }}' }, next: [{ else: end }] }\n"})
	wantProblems(t, ps, "5: error: undefined field 'mergd'", `5: error: unknown stage "nowhere"`, `6: error: stage "b" is unreachable`, "6: error: undefined field 'nope'")
}

func TestCheckBrokenStructuresDoNotPanic(t *testing.T) {
	for _, stage := range []string{
		"waitFor: [{ event: ticket.commented, to: end }], timeout: 1d, onTimeout: end, next: [{ else: end }, { else: end }]",
		"parallel: {}, next: [{ else: end }]",
		"workflow: m, forEach: '[1]', next: [{ else: end }]",
		"action: x.y, next: [{ if: result.a, to: end }, { else: end }]",
		"waitFor: [{ event: x.y, if: event.a, to: end }], timeout: 1d, onTimeout: end",
		"run: {}, next: [{ else: end }]",
	} {
		if p, ps := checkFiles(t, map[string]string{"m": assigned + "start: a\nstages:\n  a: { " + stage + " }\n"}); p != nil || !HasErrors(ps) {
			t.Errorf("%s passes", stage)
		}
	}
}

func TestCheckGoesOnBesidesBrokenFiles(t *testing.T) {
	file := func(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte("apiVersion: orchivio/v1\n" + s)} }
	s, ps := Load(fstest.MapFS{
		"workflows/bad.yaml":  file("inputs: { n: { type: nope } }\nstart: a\nstages:\n  a: { acess: read }\n"),
		"workflows/list.yaml": {Data: []byte("- a\n")},
		"workflows/good.yaml": file(assigned + "start: a\nstages:\n  a: { workflow: bad, with: { n: 1 }, next: [{ if: ticket.nope, to: b }, { else: b }] }\n  b: { workflow: list, next: [{ else: end }] }\n"),
	})
	wantProblems(t, ps, `2: error: unknown type "nope"`, `5: error: unknown field "acess"`, "1: error: must be a mapping")
	p, ps := Check(s)
	wantProblems(t, ps, "5: error: undefined field 'nope'")
	if p != nil {
		t.Error("a program despite broken files")
	}
}

func TestCronZonePrefixDoesNotPanic(t *testing.T) {
	for _, spec := range []string{"TZ=UTC", "CRON_TZ=UTC", "TZ=UTC 0 3 * * 1"} {
		w := mustParse(t, "apiVersion: orchivio/v1\ntriggers: [{ cron: '"+spec+"' }]\nstart: a\nstages:\n  a: { action: pr.open, next: [{ else: end }] }\n")
		wantProblems(t, checkStructure(testSet(t, w), w), "2: error: invalid cron")
	}
}

func TestStageNamesDoNotCollide(t *testing.T) {
	ps := scopeProblems(t, onAssigned+"  a: { agent: dev, access: none, prompt: hi, result: { plan: { type: string } }, next: [{ else: a_result }] }\n"+
		"  a_result: { action: ticket.comment, with: { text: '${{ stages.a.result.plan }}' }, next: [{ else: end }] }\n", true)
	wantProblems(t, ps)
}

func TestTicketBehindOnExhausted(t *testing.T) {
	doc := func(edges string) string {
		return onAssigned + "  a:\n    action: pr.merge\n    next: " + edges + "\n  tell: { action: ticket.comment, with: { text: hi }, next: [{ else: end }] }\n"
	}
	for _, edges := range []string{
		`[{ if: ticket != null && !result.merged, to: a, maxAttempts: 3, onExhausted: tell }, { else: end }]`,
		`[{ if: ticket == null || result.merged, to: end }, { else: a, maxAttempts: 3, onExhausted: tell }]`,
	} {
		wantProblems(t, scopeProblems(t, doc(edges), false))
	}
	wantProblems(t, scopeProblems(t, doc(`[{ if: result.merged, to: end }, { else: a, maxAttempts: 3, onExhausted: tell }]`), false), "8: error: ticket.comment needs a ticket")
}

func TestNegatedTicketCheck(t *testing.T) {
	for src, want := range map[string]bool{
		`!(ticket == null)`: true, `!(ticket == null || ints == [])`: true, `!(ticket != null)`: false, `!(ticket == null && ints == [])`: false,
	} {
		x, err := testEnv(t).Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if x.GuardsTicket() != want {
			t.Errorf("%s: %v", src, !want)
		}
	}
	x, _ := testEnv(t).Compile(`!(ticket == null) && ticket.status == "x"`)
	if x.NeedsTicket() {
		t.Error("guarded use reported")
	}
}

func TestTriggeredWorkflowInputsNeedDefaults(t *testing.T) {
	_, ps := checkFiles(t, map[string]string{"m": assigned + "inputs:\n  task: { type: string }\n  opt: { type: string, default: x }\n" + setStatus})
	wantProblems(t, ps, `4: error: input "task" needs a default, triggers cannot set it`)
}

func TestLiteralsAreCheckedAgainstTheSchema(t *testing.T) {
	_, ps := checkFiles(t, map[string]string{
		"m": assigned + calls("s", ", with: { size: huge, names: [1] }"),
		"s": "inputs: { size: { type: string, enum: [small, large] }, names: { type: array, items: { type: string } } }\n" + setStatus})
	wantProblems(t, ps, "5: error: names[0]: want string", "5: error: size: want one of small, large")
}

func TestNumbersCompareWithWholeNumbers(t *testing.T) {
	ps := scopeProblems(t, onAssigned+"  a: { agent: dev, access: none, prompt: hi, result: { score: { type: number } }, next: [{ if: result.score > 5, to: end }, { else: end }] }\n", true)
	wantProblems(t, ps)
}

func TestCaseRejectsNonTextKeys(t *testing.T) {
	_, ps := ParseCase("c", []byte("inputs: {}\nticket: { ref: A-1, 1: x }\n"))
	wantProblems(t, ps, "2: error: field names must be plain text")
}

// a ?? "" == "x" means a ?? ("" == "x"), which is a text at run time.
func TestConditionChecksEveryPartOfCoalesce(t *testing.T) {
	doc := func(cond string) string {
		return onAssigned + "  a:\n    action: pr.merge\n    next:\n      - if: '" + cond + "'\n        to: end\n      - else: end\n"
	}
	wantProblems(t, scopeProblems(t, doc(`ticket.status ?? "" == "Test"`), true), "8: error: if must be true or false, but ticket.status is string")
	wantProblems(t, scopeProblems(t, doc(`ticket.status == "Test" ?? false`), true))
}
