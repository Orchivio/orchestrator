package workflow

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

func compileSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(JSONSchema(name)))
	if err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(name, doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile(name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func validate(t *testing.T, s *jsonschema.Schema, data []byte) error {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	return s.Validate(v)
}

func TestJSONSchemaAcceptsWhatTheParserAccepts(t *testing.T) {
	for name, parse := range map[string]func(string, []byte) []Problem{
		"agent":    func(f string, d []byte) []Problem { _, ps := ParseAgent(f, d); return ps },
		"workflow": func(f string, d []byte) []Problem { _, ps := ParseWorkflow(f, d); return ps },
	} {
		s := compileSchema(t, name)
		files, _ := filepath.Glob(examplesDir + "/" + name + "s/*.yaml")
		if len(files) == 0 {
			t.Fatalf("no examples for %s", name)
		}
		for _, file := range append(files, "testdata/schema/"+name+".yaml") {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			wantProblems(t, parse(file, data))
			if err := validate(t, s, data); err != nil {
				t.Errorf("%s: %v", file, err)
			}
		}
	}
}

func TestJSONSchemaRejects(t *testing.T) {
	const agent, wf = "apiVersion: orchivio/v1\ninstructions: x\n", "apiVersion: orchivio/v1\nstart: a\nstages:\n  a: "
	for doc, name := range map[string]string{
		agent + "modle: x": "agent", agent + "access: rw": "agent", agent + "mcp: { a: {} }": "agent", "apiVersion: orchivio/v1": "agent",
		wf + "{ agnt: x }": "workflow", wf + "{ action: pr.opn }": "workflow", wf + "{ next: [{ if: x }] }": "workflow",
		wf + "{ waitFor: [{ event: nope, to: a }] }": "workflow", wf + "{ parallel: { x: { prmpt: a } } }": "workflow",
	} {
		if validate(t, compileSchema(t, name), []byte(doc)) == nil {
			t.Errorf("accepted: %s", doc)
		}
	}
}

// The lists of events and actions exist twice, here they are compared.
func TestJSONSchemaKnowsEventsAndActions(t *testing.T) {
	defs := func(name string) []string {
		var doc struct {
			Definitions map[string]struct{ Enum []string }
		}
		if err := yaml.Unmarshal(JSONSchema("workflow"), &doc); err != nil { // JSON is YAML
			t.Fatal(err)
		}
		return slices.Sorted(slices.Values(doc.Definitions[name].Enum))
	}
	if got, want := defs("action"), sortedKeys(actions); !slices.Equal(got, want) {
		t.Errorf("actions = %v, want %v", got, want)
	}
	if got, want := strings.Join(append(defs("event"), cronEvent), " "), sortedKeys(events); got == "" || !slices.Equal(slices.Sorted(slices.Values(strings.Fields(got))), want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}
