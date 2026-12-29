package workflow

import (
	"os"
	"reflect"
	"testing"
	"testing/fstest"
)

const examplesDir = "testdata/examples"

func loadExamples(t *testing.T) *Set {
	t.Helper()
	s, ps := Load(os.DirFS(examplesDir))
	wantProblems(t, ps)
	return s
}

func TestLoadExamples(t *testing.T) {
	s := loadExamples(t)
	if len(s.Workflows) != 9 || len(s.Agents) != 4 {
		t.Fatalf("%d workflows, %d agents", len(s.Workflows), len(s.Agents))
	}
	if got, want := s.Workflows["feature"].Order, []string{"triage", "plan", "announce", "approval", "build"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v", got)
	}
	if s.Agents["analyst"].Model != "opus" {
		t.Errorf("analyst = %+v", s.Agents["analyst"])
	}
}

func TestLoadEmptyDir(t *testing.T) {
	_, ps := Load(fstest.MapFS{})
	wantProblems(t, ps, "0: error: no workflows found in workflows/")
	if got := ps[0].String(); got != "error: no workflows found in workflows/" {
		t.Errorf("String() = %q", got)
	}
}

func TestLoadIgnoresOtherFiles(t *testing.T) {
	ok := &fstest.MapFile{Data: []byte("apiVersion: orchivio/v1\nstart: a\nstages:\n  a: {}\n")}
	s, ps := Load(fstest.MapFS{"workflows/README.md": ok, "workflows/a.yaml": ok, "workflows/main.yml": ok, "workflows/Bad_Name.yaml": ok})
	wantProblems(t, ps, `0: error: invalid file name`, "0: error: use the .yaml extension")
	if len(s.Workflows) != 1 {
		t.Errorf("workflows = %v", s.Workflows)
	}
}
