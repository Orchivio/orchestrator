package workflow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrNoMatch means that no entry of next applies; the run fails.
var ErrNoMatch = errors.New("no condition matched")

// Scope holds the values expressions can read. A nil Ticket means none.
type Scope struct {
	Event, Ticket, Inputs, Input map[string]any
	Result                       any
	Stages                       map[string]any // name -> {"result": ...}
}

func (s Scope) vars() map[string]any {
	vars := map[string]any{"event": orEmpty(s.Event), "ticket": nil, "inputs": orEmpty(s.Inputs), "input": orEmpty(s.Input),
		"result": s.Result, "results": s.Result, "stages": orEmpty(s.Stages)}
	if s.Ticket != nil {
		vars["ticket"] = s.Ticket
	}
	return vars
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

// Choice is the step a finished or woken stage takes.
type Choice struct {
	Edge      int    // index in next or waitFor
	Condition string // text of the condition, "else" for the fallback
	To        string
	Input     map[string]any
	Exhausted bool // maxAttempts was used up, To is onExhausted
}

// EdgeKey names an edge in the attempt counts of a run.
func EdgeKey(stage string, edge int) string { return fmt.Sprintf("%s#%d", stage, edge) }

// Next chooses the step after a finished stage; sc.Result is its result. used
// counts how often each edge was taken. The caller adds to it, unless the
// choice is Exhausted.
func (p *Program) Next(workflow, stage string, sc Scope, used map[string]int) (Choice, error) {
	for i := range p.Set.Workflows[workflow].Stages[stage].Next {
		e := &p.Set.Workflows[workflow].Stages[stage].Next[i]
		ok, err := p.holds(workflow, &e.If, sc)
		if err != nil {
			return Choice{}, err
		}
		if ok {
			return p.take(workflow, stage, i, e, sc, used)
		}
	}
	return Choice{}, ErrNoMatch
}

// Wake checks an event against a waiting stage; sc.Event is that event.
// Entries without allow use starter, the allow of the trigger.
func (p *Program) Wake(workflow, stage string, sc Scope, eventType string, groups []string, starter *Allow, used map[string]int) (Choice, bool, error) {
	on := p.Set.Workflows[workflow].Stages[stage].Wait.On
	for i := range on {
		e := &on[i]
		allow := e.Allow
		if allow == nil {
			allow = starter
		}
		if e.Event.Value != eventType || !allow.permits(groups) {
			continue
		}
		ok, err := p.holds(workflow, &e.If, sc)
		if err != nil {
			return Choice{}, false, err
		}
		if ok {
			c, err := p.take(workflow, stage, i, &e.Edge, sc, used)
			return c, err == nil, err
		}
	}
	return Choice{}, false, nil
}

// Starts returns the first trigger that matches, or nil and the reason why
// none does.
func (p *Program) Starts(workflow, eventType string, sc Scope, groups []string) (*Trigger, string, error) {
	w := p.Set.Workflows[workflow]
	var reasons []string
	for i := range w.Triggers {
		t := &w.Triggers[i]
		if t.Cron.Value != "" && eventType == cronEvent {
			return t, "", nil
		}
		if t.Event.Value != eventType {
			continue
		}
		ok, err := p.holds(workflow, &t.If, sc)
		switch {
		case err != nil:
			return nil, "", err
		case !ok:
			reasons = append(reasons, fmt.Sprintf("%s:%d: condition is false: %s", w.File, t.Line, t.If.Value))
		case !t.Allow.permits(groups):
			reasons = append(reasons, fmt.Sprintf("%s:%d: allowed only for %s", w.File, t.Line, strings.Join(t.Allow.Groups, ", ")))
		default:
			return t, "", nil
		}
	}
	if reasons == nil {
		return nil, fmt.Sprintf("%s has no trigger for %s", w.File, eventType), nil
	}
	return nil, strings.Join(reasons, "; "), nil
}

// permits is false for a nil Allow: nobody was named.
func (a *Allow) permits(groups []string) bool {
	return a != nil && (a.Anyone || slices.ContainsFunc(groups, func(g string) bool { return slices.Contains(a.Groups, g) }))
}

// holds evaluates a condition; an empty one is always true.
func (p *Program) holds(workflow string, cond *Text, sc Scope) (bool, error) {
	if cond.Value == "" {
		return true, nil
	}
	v, err := p.code[workflow].exprs[cond].Eval(sc.vars())
	if err != nil {
		return false, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("%s: want true or false, got %v", cond.Value, v)
	}
	return b, nil
}

func (p *Program) take(workflow, stage string, i int, e *Edge, sc Scope, used map[string]int) (Choice, error) {
	c := Choice{Edge: i, Condition: e.If.Value, To: e.To.Value, Input: map[string]any{}}
	if e.Else {
		c.Condition = "else"
	}
	if e.MaxAttempts > 0 && used[EdgeKey(stage, i)] >= e.MaxAttempts {
		c.To, c.Exhausted = e.OnExhausted.Value, true
		return c, nil
	}
	input, err := p.values(workflow, e.With, sc.vars())
	if err != nil {
		return Choice{}, err
	}
	c.Input = input
	return c, nil
}

// values evaluates the entries of with or env.
func (p *Program) values(workflow string, with map[string]Value, vars map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(with))
	for _, k := range sortedKeys(with) {
		v := with[k]
		if v.Text == nil {
			out[k] = v.Literal
			continue
		}
		val, err := p.text(workflow, v.Text, vars)
		if err != nil {
			return nil, err
		}
		out[k] = val
	}
	return out, nil
}

// text evaluates a template; an empty one stays an empty text.
func (p *Program) text(workflow string, t *Text, vars map[string]any) (any, error) {
	tpl := p.code[workflow].templates[t]
	if tpl == nil {
		return t.Value, nil
	}
	return tpl.Eval(vars)
}

// InputFor completes the input of an edge: fields only other edges set are
// empty.
func (p *Program) InputFor(workflow, stage string, given map[string]any) map[string]any {
	out := map[string]any{}
	for k, s := range p.Set.Workflows[workflow].inputSchema(stage).Fields {
		out[k] = s.Zero()
		if s.Type == typeAny {
			out[k] = ""
		}
	}
	for k, v := range given {
		out[k] = v
	}
	return out
}
