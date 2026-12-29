package workflow

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"cel.dev/cel-go/cel"
)

func testEnv(t *testing.T) *Env {
	t.Helper()
	obj := cel.ObjectType
	env, err := NewEnv(map[string]*cel.Type{
		"ticket": obj("Ticket"), "stages": obj("Stages"), "results": cel.ListType(obj("Result")),
		"a": obj("A"), "ints": cel.ListType(cel.IntType), "urls": cel.ListType(cel.StringType), "nothing": cel.DynType,
	}, Objects{
		"Ticket": {"status": cel.StringType, "labels": cel.ListType(cel.StringType)},
		"Stages": {"plan": obj("Plan")}, "Plan": {"result": obj("PlanResult")}, "PlanResult": {"plan": cel.StringType},
		"Result": {"passed": cel.BoolType},
		"A":      {"b": cel.StringType, "c": cel.StringType, "n": cel.IntType},
	})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func testVars() map[string]any {
	return map[string]any{
		"ticket":  map[string]any{"status": "Code Review", "labels": []any{"bug"}},
		"stages":  map[string]any{},
		"results": []any{map[string]any{"passed": true}},
		"a":       map[string]any{"c": "C"},
		"ints":    []any{int64(1)},
		"urls":    []any{"u1"},
	}
}

func TestCompile(t *testing.T) {
	env := testEnv(t)
	for _, src := range []string{`ticket != null && ticket.status == "Code Review"`, `"bug" in ticket.labels`, `results.all(r, r.passed)`} {
		x, err := env.Compile(src)
		if err != nil {
			t.Errorf("%s: %v", src, err)
			continue
		}
		if v, err := x.Eval(testVars()); err != nil || v != true {
			t.Errorf("%s = %v, %v", src, v, err)
		}
	}
	for src, want := range map[string]string{
		`ticket.staus == "x"`: "undefined field 'staus'",
		`ticket.status == 3`:  "no matching overload",
		`nosuch`:              "undeclared reference",
		``:                    "empty expression",
	} {
		if _, err := env.Compile(src); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", src, err, want)
		}
	}
}

func eval(t *testing.T, src string) (any, error) {
	t.Helper()
	x, err := testEnv(t).Compile(src)
	if err != nil {
		t.Fatalf("%s: %v", src, err)
	}
	return x.Eval(testVars())
}

func TestEvalReturnsPlainValues(t *testing.T) {
	for src, want := range map[string]any{
		`results.map(r, r.passed)`:   []any{true},
		`{"x": [1, 2.5], "y": null}`: map[string]any{"x": []any{int64(1), 2.5}, "y": nil},
		`results`:                    []any{map[string]any{"passed": true}},
		`size(ints)`:                 int64(1),
		`nothing`:                    nil, // declared but not given
	} {
		if got, err := eval(t, src); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, %v, want %#v", src, got, err, want)
		}
	}
}

func TestEvalMissingNamesPath(t *testing.T) {
	if _, err := eval(t, `"x" + stages.plan.result.plan`); err == nil || !strings.Contains(err.Error(), "stages.plan.result.plan") {
		t.Errorf("error = %v", err)
	}
}

func TestCoalesce(t *testing.T) {
	for src, want := range map[string]any{
		`a.b ?? "x"`:                        "x",
		`a.c ?? "x"`:                        "C",
		`a.b ?? a.c ?? "x"`:                 "C",
		`"a ?? b"`:                          "a ?? b",
		`'it\'s ?? ' + "ok"`:                "it's ?? ok",
		`r"\" + "??"`:                       `\??`,
		`"""a "?? b"""`:                     `a "?? b`,
		`stages.plan.result.plan ?? "none"`: "none",
	} {
		if got, err := eval(t, src); err != nil || got != want {
			t.Errorf("%s = %v, %v, want %v", src, got, err, want)
		}
	}
	if _, err := eval(t, `ints[5] ?? 0`); err == nil {
		t.Error("an index error must not be swallowed")
	}
	for _, src := range []string{`?? "x"`, `a.b ??`, `(a.b ?? "x") + "y"`} {
		if _, err := testEnv(t).Compile(src); err == nil {
			t.Errorf("%s compiles", src)
		}
	}
	x, _ := testEnv(t).Compile(`a.b ?? 3`)
	if !x.Type().IsExactType(cel.DynType) {
		t.Errorf("mixed type = %s", x.Type())
	}
}

func TestCostLimit(t *testing.T) {
	big := make([]any, 1000)
	for i := range big {
		big[i] = int64(i)
	}
	x, err := testEnv(t).Compile(`ints.all(x, ints.all(y, ints.all(z, x + y + z >= 0)))`)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := x.Eval(map[string]any{"ints": big}); err == nil {
		t.Error("no error")
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

func TestStageRefs(t *testing.T) {
	for src, want := range map[string]map[string]bool{
		`stages.plan.result.plan`:                            {"plan": false},
		`stages.plan.result.plan ?? "x"`:                     {"plan": true},
		`stages.plan.result.plan ?? stages.plan.result.plan`: {"plan": false},
		`ticket.status`:                                      {},
	} {
		x, err := testEnv(t).Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if got := x.StageRefs(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", src, got, want)
		}
	}
}

func TestGuardsTicket(t *testing.T) {
	for src, want := range map[string]bool{
		`ticket != null`: true, `null != ticket`: true, `ints == [] && ticket != null`: true,
		`(ints == [] && ticket != null) && true`: true,
		`ticket != null || ints == []`:           false, `ticket == null`: false, `!(ticket != null)`: false,
	} {
		x, err := testEnv(t).Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if got := x.GuardsTicket(); got != want {
			t.Errorf("%s: %v", src, got)
		}
	}
}
