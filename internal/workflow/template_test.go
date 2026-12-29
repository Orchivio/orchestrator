package workflow

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestTemplate(t *testing.T) {
	for src, want := range map[string]any{
		`PR: ${{ urls }}`:                `PR: ["u1"]`,
		`${{ urls }}`:                    []any{"u1"},
		`x${{ nothing }}y`:               "xy",
		`plain text $ {{ }}`:             "plain text $ {{ }}",
		`${{ "}}" }}`:                    "}}",
		`${{ {"a": {"b": "<1>"}} }}!`:    `{"a":{"b":"<1>"}}!`,
		`${{ a.c }}-${{ size(ints) }}`:   "C-1",
		"${{ a.b ?? \"none\" }}, really": "none, really",
	} {
		tpl, err := testEnv(t).CompileTemplate(src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if got, err := tpl.Eval(testVars()); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, %v, want %#v", src, got, err, want)
		}
	}
}

func TestTemplateErrors(t *testing.T) {
	if _, err := testEnv(t).CompileTemplate("${{ a"); err == nil || !strings.Contains(err.Error(), "unclosed ${{") {
		t.Errorf("error = %v", err)
	}
	for src, line := range map[string]int{"one\ntwo\n${{ a.x }}": 2, "one\n${{\n  a.c +\n  a.x }}": 3, "${{ a.b ??\n a.x }}": 1} {
		_, err := testEnv(t).CompileTemplate(src)
		var xe *ExprError
		if !errors.As(err, &xe) || xe.Line != line || !strings.Contains(xe.Message, "undefined field 'x'") {
			t.Errorf("%q: %+v, want line %d", src, err, line)
		}
	}
}
