package workflow

import (
	"reflect"
	"strings"
	"testing"
)

func TestSchemaNormalize(t *testing.T) {
	str := &Schema{Type: "string", Required: true}
	s := &Schema{Type: "object", Fields: map[string]*Schema{
		"size": {Type: "string", Enum: []string{"small", "large"}, Required: true},
		"n":    {Type: "integer"},
		"x":    {Type: "number"},
		"repo": {Type: "repo"},
		"updates": {Type: "array", Items: &Schema{Type: "object", Fields: map[string]*Schema{
			"name": str}}},
	}}
	got, err := s.Normalize(map[string]any{"size": "small", "n": 3.0, "x": int64(2), "repo": "acme/web",
		"updates": []any{map[string]any{"name": "a"}}})
	want := map[string]any{"size": "small", "n": int64(3), "x": 2.0, "repo": "acme/web", "updates": []any{map[string]any{"name": "a"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, %v", got, err)
	}
	for want, in := range map[string]map[string]any{
		"size: missing":                  {},
		"size: want one of small, large": {"size": "huge"},
		"n: want integer":                {"size": "small", "n": 3.5},
		"updates[1].name: want string":   {"size": "small", "updates": []any{map[string]any{"name": "a"}, map[string]any{"name": int64(1)}}},
		`unknown field "extra"`:          {"size": "small", "extra": true},
		"updates: want array":            {"size": "small", "updates": "a"},
	} {
		if _, err := s.Normalize(in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: error = %v, want %q", in, err, want)
		}
	}
	if _, err := s.Normalize(nil); err == nil {
		t.Error("nil accepted")
	}
}

func TestSchemaZero(t *testing.T) {
	s := &Schema{Type: "object", Fields: map[string]*Schema{"s": {Type: "string"}, "l": {Type: "array"}, "d": {Type: "string", Default: "."}}}
	if got := s.Zero(); !reflect.DeepEqual(got, map[string]any{"s": "", "l": []any{}, "d": "."}) {
		t.Errorf("got %#v", got)
	}
}

func TestParseDefault(t *testing.T) {
	doc := func(d string) []byte {
		return []byte("apiVersion: orchivio/v1\ninputs:\n  x: { type: integer, default: " + d + " }\nstart: a\nstages:\n  a: {}\n")
	}
	w, ps := ParseWorkflow("x", doc("3"))
	wantProblems(t, ps)
	if x := w.Inputs["x"]; x.Default != int64(3) || x.Required {
		t.Errorf("input = %+v", x)
	}
	_, ps = ParseWorkflow("x", doc("a"))
	wantProblems(t, ps, "3: error: default: want integer")
}
