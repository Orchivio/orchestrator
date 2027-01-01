package workflow

import (
	"fmt"
	"maps"
	"strings"

	"cel.dev/cel-go/cel"
)

const feedbackInput = "feedback" // set by answers to a question, so always known

// compiled holds the expressions of one workflow, keyed by their place in the
// model.
type compiled struct {
	exprs     map[*Text]*Expr
	templates map[*Text]*Template
	usesEvent bool            // a stage reads the triggering event
	noTicket  map[string]bool // stages a run without a ticket can reach
}

// scope is what the expressions at one place can see.
type scope struct {
	env      *Env
	stage    string            // "" outside of stages
	inNext   bool              // the stage itself has finished
	noTicket bool              // ticket may be null
	hints    map[string]string // variable -> why it is not there
}

type scopeChecker struct {
	checker
	out *compiled
	scopeStart
	inputs *Schema
}

// scopeStart is what is known about a workflow before its expressions.
type scopeStart struct {
	noTicket   bool   // a run may start without a ticket
	caller     string // workflow that calls without a ticket, for messages
	incomplete bool   // steps are missing because of errors, so do not judge by ways through the workflow
}

// checkScopes compiles every expression against what is known at its place.
// Without ticketAtStart, or if a trigger may bring none, the stages have to
// cope with a missing ticket.
func checkScopes(s *Set, w *Workflow, ticketAtStart bool) (*compiled, []Problem) {
	return checkScopesFrom(s, w, scopeStart{noTicket: !ticketAtStart})
}

func checkScopesFrom(s *Set, w *Workflow, start scopeStart) (*compiled, []Problem) {
	c := &scopeChecker{checker: checker{set: s, w: w}, scopeStart: start, inputs: object(w.Inputs),
		out: &compiled{exprs: map[*Text]*Expr{}, templates: map[*Text]*Template{}}}
	c.triggers()
	for i := range w.Repos {
		r := &w.Repos[i]
		c.condition(c.scope("", false, map[string]*Schema{"ticket": ticketSchema, "inputs": c.inputs}, c.noTicket), &r.If)
	}
	// Edges first: their conditions decide where a ticket is certain.
	for _, name := range w.Order {
		c.edges(w.Stages[name])
	}
	nullable := c.stagesWithoutTicket()
	c.out.noTicket = nullable
	for _, name := range w.Order {
		c.activity(w.Stages[name], nullable[name])
	}
	for _, name := range w.Order {
		c.edgeTickets(w.Stages[name], nullable[name])
	}
	return c.out, c.problems
}

func (c *scopeChecker) triggers() {
	for i := range c.w.Triggers {
		t := &c.w.Triggers[i]
		def := t.def()
		c.condition(c.scope("", false, map[string]*Schema{"ticket": ticketSchema, "event": object(def.Fields)}, !def.HasTicket), &t.If)
		if x := c.out.exprs[&t.If]; !def.HasTicket && (x == nil || !x.GuardsTicket()) {
			c.noTicket, c.caller = true, "" // its own fault, no need to look at callers
		}
	}
}

// scope declares the variables; a nil schema leaves one out.
func (c *scopeChecker) scope(stage string, inNext bool, vars map[string]*Schema, noTicket bool) *scope {
	objs := Objects{}
	types := map[string]*cel.Type{}
	for name, s := range vars {
		if s != nil {
			types[name] = s.CELType(name, objs)
		}
	}
	env, err := NewEnv(types, objs)
	if err != nil { // only possible through a mistake in the built-in types
		panic(err)
	}
	return &scope{env: env, stage: stage, inNext: inNext, noTicket: noTicket, hints: map[string]string{}}
}

// stageVars lists what every place in a stage can see.
func (c *scopeChecker) stageVars(st *Stage) map[string]*Schema {
	vars := map[string]*Schema{"ticket": ticketSchema, "inputs": c.inputs, "input": c.w.inputSchema(st.Name),
		"stages": c.w.stagesSchema(), "event": c.w.eventSchema()}
	if c.incomplete {
		vars["input"] = kind(typeAny)
	}
	return vars
}

func (c *scopeChecker) stageScope(st *Stage, inNext bool, vars map[string]*Schema, noTicket bool) *scope {
	if st.Name != "" && inNext && st.hasActivity() {
		name, s := st.resultVar()
		vars[name] = s
	} else {
		c.previousResult(st, vars)
	}
	sc := c.scope(st.Name, inNext, vars, noTicket)
	sc.hints["event"] = "event is only known in workflows with triggers, pass it via with"
	sc.hints["result"] = "result is not set or not the same on every way here, use stages.<name>.result"
	sc.hints["results"] = sc.hints["result"]
	return sc
}

// previousResult declares result or results if every way into the stage
// brings the same kind.
func (c *scopeChecker) previousResult(st *Stage, vars map[string]*Schema) {
	if c.incomplete {
		vars["result"], vars["results"] = kind(typeAny), kind(typeAny)
		return
	}
	name := ""
	var schema *Schema
	for prev := range c.w.previous(st.Name) {
		if prev == "" {
			return
		}
		n, s := c.w.Stages[prev].resultVar()
		if name != "" && (n != name || signature(s) != signature(schema)) {
			return
		}
		name, schema = n, s
	}
	if name != "" {
		vars[name] = schema
	}
}

func (c *scopeChecker) edges(st *Stage) {
	noTicket := false // checked later, in edgeTickets
	if st.Wait == nil {
		sc := c.stageScope(st, true, c.stageVars(st), noTicket)
		for i := range st.Next {
			c.edgeExprs(sc, &st.Next[i])
		}
		return
	}
	for i := range st.Wait.On {
		e := &st.Wait.On[i]
		vars := c.stageVars(st)
		vars["event"] = object(events[e.Event.Value].Fields)
		before := c.out.usesEvent
		c.edgeExprs(c.stageScope(st, true, vars, noTicket), &e.Edge)
		c.out.usesEvent = before // this is the arriving event, not the triggering one
	}
}

func (c *scopeChecker) edgeExprs(sc *scope, e *Edge) {
	c.condition(sc, &e.If)
	for _, k := range sortedKeys(e.With) {
		c.value(sc, e.With[k])
	}
}

// edgeTickets repeats the ticket check for edges, now that it is known where
// a ticket may be missing.
func (c *scopeChecker) edgeTickets(st *Stage, noTicket bool) {
	if !noTicket {
		return
	}
	caught := false // an earlier edge took every run without a ticket
	for i, e := range st.outEdges() {
		if st.Wait != nil && events[st.Wait.On[i].Event.Value].HasTicket {
			continue
		}
		x := c.out.exprs[&e.If]
		if !caught && x != nil {
			c.ticketUse(x, e.If.Line)
		}
		if !caught && (x == nil || !x.GuardsTicket()) {
			for _, k := range sortedKeys(e.With) {
				if v := e.With[k]; v.Text != nil && c.out.templates[v.Text] != nil {
					for _, x := range c.out.templates[v.Text].Exprs() {
						c.ticketUse(x, v.Text.Line)
					}
				}
			}
		}
		caught = caught || st.Wait == nil && x != nil && x.CatchesNoTicket()
	}
}

// stagesWithoutTicket finds the stages a run without a ticket can reach.
func (c *scopeChecker) stagesWithoutTicket() map[string]bool {
	if !c.noTicket {
		return nil
	}
	return c.w.reach(c.w.Start.Value, func(from string, l link) bool {
		st := c.w.Stages[from]
		for i, e := range st.outEdges() {
			x := c.out.exprs[&e.If]
			if e == l.Edge {
				return (x == nil || !x.GuardsTicket()) && (st.Wait == nil || !events[st.Wait.On[i].Event.Value].HasTicket)
			}
			if l.Edge != nil && st.Wait == nil && x != nil && x.CatchesNoTicket() {
				return false
			}
		}
		return true
	})
}

func (c *scopeChecker) activity(st *Stage, noTicket bool) {
	sc := c.stageScope(st, false, c.stageVars(st), noTicket)
	switch {
	case st.Agent != nil:
		c.template(sc, &st.Agent.Prompt)
	case st.Run != nil:
		c.run(sc, st.Run)
	case st.Action != nil:
		def := actions[st.Action.Name.Value]
		if def.NeedsTicket && noTicket {
			c.errorf(st.Action.Name.Line, "%s needs a ticket, but there may be none here; check ticket != null before%s", st.Action.Name.Value, c.calledBy())
		}
		c.with(sc, st.Action.With, def.With, st.Action.Name.Line)
	case st.Workflow != nil:
		c.call(st, sc, noTicket)
	}
	for i := range st.Parallel {
		if b := &st.Parallel[i]; b.Agent != nil {
			c.template(sc, &b.Agent.Prompt)
		} else {
			c.run(sc, b.Run)
		}
	}
}

func (c *scopeChecker) run(sc *scope, r *RunStep) {
	for _, m := range []map[string]Value{r.With, r.Env} {
		for _, k := range sortedKeys(m) {
			c.value(sc, m[k])
		}
	}
}

func (c *scopeChecker) call(st *Stage, sc *scope, noTicket bool) {
	call := st.Workflow
	if t := c.template(sc, &call.Repos); t != nil && !fits(texts(), t.Type()) && !fits(kind("string"), t.Type()) {
		c.errorf(call.Repos.Line, "repos must be a list of repositories, is %s", t.Type())
	}
	if f := call.ForEach; f != nil {
		item := c.forEachItem(sc, f)
		vars := c.stageVars(st)
		inner := c.stageScope(st, false, vars, noTicket)
		env, err := inner.env.with(f.As.Value, item)
		if err != nil {
			c.errorf(f.As.Line, "%v", err)
			return
		}
		inner.env = env
		if x := c.expr(inner, &f.Key); x != nil && !fits(kind("string"), x.Type()) {
			c.errorf(f.Key.Line, "key must be string, is %s", x.Type())
		}
		sc = inner
	}
	target := c.set.Workflows[call.Name.Value]
	if target == nil {
		c.errorf(call.Name.Line, "unknown workflow %q, expected %s/%s.yaml", call.Name.Value, workflowsDir, call.Name.Value)
		return
	}
	if !c.set.broken[target.Name] {
		c.with(sc, call.With, target.Inputs, call.Name.Line)
	}
}

func (c *scopeChecker) forEachItem(sc *scope, f *ForEach) *cel.Type {
	x := c.expr(sc, &f.List)
	if x == nil {
		return cel.DynType
	}
	t := x.Type()
	if !fits(kind("array"), t) {
		c.errorf(f.List.Line, "forEach must be a list, is %s", t)
	}
	if t.Kind() == cel.ListKind && len(t.Parameters()) == 1 {
		return t.Parameters()[0]
	}
	return cel.DynType
}

// with compares the given values with the declared fields.
func (c *scopeChecker) with(sc *scope, values map[string]Value, fields map[string]*Schema, line int) {
	for _, k := range sortedKeys(fields) {
		if _, ok := values[k]; !ok && fields[k].Required {
			c.errorf(line, "%s is missing in with", k)
		}
	}
	for _, k := range sortedKeys(values) {
		v := values[k]
		t := c.value(sc, v)
		if fields[k] == nil {
			c.errorf(v.Line, "unknown field %q", k)
		} else if t != nil && !fits(fields[k], t) {
			c.errorf(v.Line, "%s must be %s, is %s", k, fields[k].Type, t)
		} else if err := v.checkLiteral(k, fields[k]); err != nil {
			c.errorf(v.Line, "%v", err)
		}
	}
}

// checkLiteral checks a value without expressions against enums and entries.
func (v Value) checkLiteral(name string, s *Schema) error {
	val := v.Literal
	if v.Text != nil {
		if strings.Contains(v.Text.Value, templateOpen) {
			return nil
		}
		val = v.Text.Value
	}
	_, err := s.normalize(name, val)
	return err
}

func (c *scopeChecker) condition(sc *scope, t *Text) {
	x := c.expr(sc, t)
	if x == nil {
		return
	}
	for _, p := range x.parts {
		switch out := p.ast.OutputType(); {
		case fits(kind("boolean"), out):
		case len(x.parts) == 1:
			c.errorf(t.Line, "if must be true or false, is %s", out)
		default:
			c.errorf(t.Line, "if must be true or false, but %s is %s", strings.TrimSpace(p.ast.Source().Content()), out)
		}
	}
}

// value returns the type of v, or nil if it does not compile.
func (c *scopeChecker) value(sc *scope, v Value) *cel.Type {
	if v.Text == nil {
		return literalType(v.Literal)
	}
	if t := c.template(sc, v.Text); t != nil {
		return t.Type()
	}
	if v.Text.Value == "" {
		return cel.StringType
	}
	return nil
}

// expr compiles t; nil means there is nothing or it was reported.
func (c *scopeChecker) expr(sc *scope, t *Text) *Expr {
	if t.Value == "" {
		return nil
	}
	x, err := sc.env.Compile(t.Value)
	if err != nil {
		c.exprError(sc, t, err)
		return nil
	}
	c.out.exprs[t] = x
	c.use(sc, x, t.Line)
	return x
}

func (c *scopeChecker) template(sc *scope, t *Text) *Template {
	if t.Value == "" {
		return nil
	}
	tpl, err := sc.env.CompileTemplate(t.Value)
	if err != nil {
		c.exprError(sc, t, err)
		return nil
	}
	c.out.templates[t] = tpl
	for _, x := range tpl.Exprs() {
		c.use(sc, x, t.Line)
	}
	return tpl
}

func (c *scopeChecker) exprError(sc *scope, t *Text, err error) {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, one := range joined.Unwrap() {
			c.exprError(sc, t, one)
		}
		return
	}
	xe := err.(*ExprError)
	msg := xe.Message
	for name, hint := range sc.hints {
		if strings.HasPrefix(msg, "undeclared reference to '"+name+"'") {
			msg = hint
			break
		}
	}
	c.errorf(t.Line+xe.Line, "%s", msg)
}

// use checks what the types cannot tell: whether values exist at run time.
func (c *scopeChecker) use(sc *scope, x *Expr, line int) {
	if sc.noTicket {
		c.ticketUse(x, line)
	}
	if sc.stage == "" {
		return
	}
	c.out.usesEvent = c.out.usesEvent || x.Uses("event")
	if c.incomplete {
		return
	}
	refs := x.StageRefs()
	for _, name := range sortedKeys(refs) {
		switch covered := refs[name]; {
		case sc.inNext && name == sc.stage:
		case !c.w.runsBefore(name, sc.stage):
			c.errorf(line+x.line, "stage %q never runs before %q", name, sc.stage)
		case !covered && !c.w.dominates(name, sc.stage):
			c.warnf(line+x.line, "stage %q may not have run, add ?? with a fallback", name)
		}
	}
}

func (c *scopeChecker) ticketUse(x *Expr, line int) {
	if x.NeedsTicket() {
		c.errorf(line+x.line, "ticket may be missing here, check ticket != null first or add ??%s", c.calledBy())
	}
}

func (c *scopeChecker) calledBy() string {
	if c.caller == "" {
		return ""
	}
	return fmt.Sprintf(" (called by %q)", c.caller)
}

// with returns a copy of the environment with one more variable.
func (e *Env) with(name string, t *cel.Type) (*Env, error) {
	env, err := e.cel.Extend(cel.Variable(name, t))
	if err != nil {
		return nil, err
	}
	return &Env{cel: env, vars: append(append([]string{}, e.vars...), name)}, nil
}

func literalType(v any) *cel.Type {
	switch v.(type) {
	case string:
		return cel.StringType
	case bool:
		return cel.BoolType
	case int64:
		return cel.IntType
	case float64:
		return cel.DoubleType
	case []any:
		return cel.ListType(cel.DynType)
	case map[string]any:
		return cel.MapType(cel.StringType, cel.DynType)
	}
	return cel.NullType
}

// fits reports whether a value of type t can satisfy s; dyn always may.
func fits(s *Schema, t *cel.Type) bool {
	if t.Kind() == cel.DynKind || s.Type == typeAny {
		return true
	}
	switch s.Type {
	case "string", "repo":
		return t.Kind() == cel.StringKind
	case "integer":
		return t.Kind() == cel.IntKind
	case "number":
		return t.Kind() == cel.DoubleKind || t.Kind() == cel.IntKind
	case "boolean":
		return t.Kind() == cel.BoolKind
	case "array":
		return t.Kind() == cel.ListKind && (s.Items == nil || len(t.Parameters()) == 0 || fits(s.Items, t.Parameters()[0]))
	}
	return t.Kind() == cel.StructKind || t.Kind() == cel.MapKind
}

func (st *Stage) hasActivity() bool {
	return st.Agent != nil || st.Run != nil || st.Action != nil || st.Workflow != nil || st.Parallel != nil || st.Wait != nil
}

// resultVar returns the name and the shape of what the stage leaves behind.
func (st *Stage) resultVar() (string, *Schema) {
	switch {
	case st.Agent != nil:
		return "result", st.Agent.resultSchema()
	case st.Run != nil:
		return "result", runResult
	case st.Action != nil:
		return "result", object(actions[st.Action.Name.Value].Result)
	case st.Workflow != nil && st.Workflow.ForEach != nil:
		return "results", &Schema{Type: "array", Items: kind(typeAny)}
	case st.Workflow != nil:
		return "result", kind(typeAny)
	case st.Parallel != nil:
		return "results", &Schema{Type: "array", Items: branchSchema(st.Parallel)}
	}
	return "result", object(nil)
}

var runResult = object(map[string]*Schema{
	"exitCode": kind("integer"), "passed": required("boolean"), "output": kind("string"), "data": kind(typeAny)})

func (a *AgentStep) resultSchema() *Schema {
	fields := maps.Clone(a.Result)
	if fields == nil {
		fields = map[string]*Schema{}
	}
	if a.Check {
		fields["passed"] = required("boolean")
		fields["findings"] = &Schema{Type: "array", Items: object(map[string]*Schema{
			"severity": kind("string"), "file": kind("string"), "line": kind("integer"), "text": kind("string")})}
	}
	fields["text"] = kind("string")
	if a.Access.Value == AccessWrite {
		fields["changedFiles"] = texts()
		fields["changedFiles"].Required = true
	}
	return object(fields)
}

func (b Branch) resultSchema() *Schema {
	if b.Agent != nil {
		return b.Agent.resultSchema()
	}
	return runResult
}

// branchName is the result field that tells the branches apart.
const branchName = "name"

// branchSchema keeps the fields all branches share.
func branchSchema(branches []Branch) *Schema {
	fields := maps.Clone(branches[0].resultSchema().Fields)
	for _, b := range branches[1:] {
		other := b.resultSchema().Fields
		maps.DeleteFunc(fields, func(name string, s *Schema) bool {
			return other[name] == nil || signature(other[name]) != signature(s)
		})
	}
	fields[branchName] = kind("string")
	return object(fields)
}

// signature describes the type of a schema, without lines and enums.
func signature(s *Schema) string {
	if s == nil {
		return "-"
	}
	sig := s.Type
	if s.Items != nil {
		sig += "[" + signature(s.Items) + "]"
	}
	if s.Fields != nil {
		sig += "{"
		for _, k := range sortedKeys(s.Fields) {
			sig += k + ":" + signature(s.Fields[k]) + ","
		}
		sig += "}"
	}
	return sig
}

// previous returns the stages whose result is the last one when the stage
// starts; "" stands for none yet.
func (w *Workflow) previous(name string) map[string]bool {
	out := map[string]bool{}
	seen := map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		if name == w.Start.Value {
			out[""] = true
		}
		for _, from := range w.Order {
			for _, l := range w.links(from) {
				if l.To != name {
					continue
				}
				if w.Stages[from].hasActivity() {
					out[from] = true
				} else {
					walk(from)
				}
			}
		}
	}
	walk(name)
	return out
}

// inputSchema joins the with fields of all edges into the stage. A field
// passed as one expression may have any type.
func (w *Workflow) inputSchema(name string) *Schema {
	fields := map[string]*Schema{feedbackInput: kind("string")}
	for _, from := range w.Order {
		for _, e := range w.Stages[from].outEdges() {
			if e.To.Value != name {
				continue
			}
			for k, v := range e.With {
				s := kind(typeAny)
				if v.Text != nil && !isSingleExpr(v.Text.Value) {
					s = kind("string")
				}
				if old := fields[k]; old != nil && old.Type != s.Type {
					s = kind(typeAny)
				}
				fields[k] = s
			}
		}
	}
	return object(fields)
}

func (w *Workflow) stagesSchema() *Schema {
	fields := map[string]*Schema{}
	for _, name := range w.Order {
		if st := w.Stages[name]; st.hasActivity() {
			_, s := st.resultVar()
			fields[name] = object(map[string]*Schema{"result": s})
		}
	}
	return object(fields)
}

// eventSchema has the fields all triggers share, or is nil without triggers.
func (w *Workflow) eventSchema() *Schema {
	if len(w.Triggers) == 0 {
		return nil
	}
	fields := maps.Clone(w.Triggers[0].def().Fields)
	for _, t := range w.Triggers[1:] {
		other := t.def().Fields
		maps.DeleteFunc(fields, func(name string, _ *Schema) bool { return other[name] == nil })
	}
	return object(fields)
}

func (t Trigger) def() eventDef {
	if t.Cron.Value != "" {
		return events[cronEvent]
	}
	return events[t.Event.Value]
}
