package workflow

import (
	"os"
	"strings"
	"testing"
)

func TestDiagramGolden(t *testing.T) {
	s := loadExamples(t)
	for _, name := range []string{"main", "build"} {
		want, err := os.ReadFile("testdata/diagram/" + name + ".mmd")
		if err != nil {
			t.Fatal(err)
		}
		if got := Diagram(s.Workflows[name]); got != string(want) {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}

func TestDiagramEscapes(t *testing.T) {
	w := mustParse(t, onAssigned+"  a:\n    next:\n      - if: |\n          ticket.title == \"a|b\"\n          || size(ticket.labels) < 3 && '#x' != ''\n        to: end\n      - else: end\n")
	got := Diagram(w)
	if want := `s_a -->|"ticket.title == #quot;a#124;b#quot; #124;#124; size(ticket.labels) #lt; 3 && '#35;x' != ''"| t_end`; !strings.Contains(got, want) {
		t.Errorf("got\n%s", got)
	}
}

func TestDiagramWait(t *testing.T) {
	got := Diagram(loadExamples(t).Workflows["feature"])
	for _, want := range []string{
		`s_approval{{"approval<br/>wait"}}`,
		`s_approval -->|"ticket.status_changed: event.to == #quot;Approved#quot;"| s_build`,
		`s_approval -->|"ticket.commented: event.command == #quot;reject#quot; (max 5)"| s_plan`,
		`s_approval -.->|"after 14d"| t_fail`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
}

func TestDiagramForEachAndCron(t *testing.T) {
	got := Diagram(loadExamples(t).Workflows["deps"])
	for _, want := range []string{`t0(["cron 0 3 * * 1 Europe/Berlin"])`, `s_update[["update<br/>workflow: build-dependency<br/>for each: result.updates"]]`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
}

func TestDiagramStable(t *testing.T) {
	w := loadExamples(t).Workflows["build"]
	for range 20 {
		if Diagram(w) != Diagram(w) {
			t.Fatal("output changes")
		}
	}
}
