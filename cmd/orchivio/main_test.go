package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	examples = "../../internal/workflow/testdata/examples"
	bugCase  = "../../internal/workflow/testdata/cases/bug.yaml"
)

func exec(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestCheck(t *testing.T) {
	broken := t.TempDir()
	if err := os.Mkdir(filepath.Join(broken, "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "workflows", "a.yaml"), []byte("apiVersion: v0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(broken, "nope")
	for name, c := range map[string]struct {
		dir, want string
		code      int
	}{
		"examples":  {examples, "9 workflows, 0 errors, 1 warning\nNot checked without a server: images, commands, groups, repositories.\n", 0},
		"broken":    {broken, "workflows/a.yaml:1: error: apiVersion", 1},
		"empty":     {t.TempDir(), "no workflows found", 1},
		"missing":   {missing, missing, 1},
		"not a dir": {bugCase, "is not a directory", 1},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := exec(t, "workflow", "check", c.dir)
			if code != c.code || !strings.Contains(out+errOut, c.want) {
				t.Errorf("code %d\n%s%s", code, out, errOut)
			}
		})
	}
}

func TestDiagram(t *testing.T) {
	code, out, _ := exec(t, "workflow", "diagram", examples, "build")
	if code != 0 || !strings.HasPrefix(out, "flowchart TD\n") {
		t.Errorf("code %d\n%s", code, out)
	}
	code, out, _ = exec(t, "workflow", "diagram", examples)
	if code != 0 || strings.Count(out, "flowchart TD\n") != 9 || !strings.HasPrefix(out, "%% approved\n") {
		t.Errorf("code %d\n%s", code, out)
	}
	code, out, errOut := exec(t, "workflow", "diagram", examples, "nope")
	if code != 1 || out != "" || !strings.Contains(errOut, `unknown workflow "nope"`) {
		t.Errorf("code %d\n%s%s", code, out, errOut)
	}
}

func TestSimulate(t *testing.T) {
	const want = `route  "bug" in ticket.labels → bug
bug/implement  else → test
bug/test  else → implement
bug/implement (2)  else → test
bug/test (2)  result.passed → reviews
bug/reviews  results.all(r, r.passed) → openPr
bug/openPr  else → report
bug/report  else → end
bug  else → end
Outcome: end
`
	for _, args := range [][]string{
		{"workflow", "simulate", "main", "--case", bugCase, "--dir", examples},
		{"workflow", "simulate", "--case", bugCase, "--dir", examples, "main"},
	} {
		if code, out, errOut := exec(t, args...); code != 0 || out != want {
			t.Errorf("code %d\n%s%s", code, out, errOut)
		}
	}
	_, out, _ := exec(t, "workflow", "simulate", "main", "--verbose", "--case", bugCase, "--dir", examples)
	if !strings.Contains(out, "    Rückmeldung aus der letzten Runde: NullPointerException\n") {
		t.Errorf("verbose:\n%s", out)
	}
}

func TestSimulateBadCase(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "case.yaml")
	if err := os.WriteFile(bad, []byte("inputs: {}\nresults: { nope: {} }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{bad: `no stage "nope"`, bad + "x": "case.yamlx"} {
		if code, _, errOut := exec(t, "workflow", "simulate", "main", "--case", file, "--dir", examples); code != 1 || !strings.Contains(errOut, want) {
			t.Errorf("code %d, %s", code, errOut)
		}
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"workflow"}, {"workflow", "nope"}, {"x", "check"}, {"workflow", "check", "a", "b"},
		{"workflow", "check", "--nope"}, {"workflow", "simulate", "main"}, {"workflow", "simulate", "--case", bugCase}} {
		if code, out, errOut := exec(t, args...); code != 2 || out != "" || !strings.Contains(errOut, "Usage:") {
			t.Errorf("%v: code %d, %q, %q", args, code, out, errOut)
		}
	}
}
