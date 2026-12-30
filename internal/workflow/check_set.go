package workflow

import (
	"fmt"
	"slices"
	"strings"
)

// maxCallDepth is how many workflows may be nested below the first one.
const maxCallDepth = 5

// Program is a checked set of workflows with compiled expressions.
type Program struct {
	Set  *Set
	code map[string]*compiled
}

// Check checks all workflows of a loaded set, except those with problems in
// the file itself. The program is nil if there is any error, also from loading.
func Check(s *Set) (*Program, []Problem) {
	c := &setChecker{set: s, code: map[string]*compiled{}}
	c.skills()
	checked := map[string]*checker{} // workflows whose expressions can be checked
	names := slices.DeleteFunc(sortedKeys(s.Workflows), func(n string) bool { return s.broken[n] })
	for _, name := range names {
		ch := newStructureCheck(s, s.Workflows[name])
		if !ch.unusable {
			checked[name] = ch
		}
		c.add(ch)
	}
	order, acyclic := c.callOrder(names)
	c.scopes(order, checked, acyclic)
	if acyclic {
		c.depth(order)
		c.repos(order)
	}
	for _, name := range names {
		c.anyone(s.Workflows[name])
		c.calls(s.Workflows[name])
	}
	c.shadowed(names)
	sortProblems(c.problems)
	if s.partial || HasErrors(c.problems) {
		return nil, c.problems
	}
	return &Program{Set: s, code: c.code}, c.problems
}

type setChecker struct {
	set      *Set
	code     map[string]*compiled
	problems []Problem
}

func (c *setChecker) on(w *Workflow) *checker { return &checker{set: c.set, w: w} }

func (c *setChecker) add(ch *checker) { c.problems = append(c.problems, ch.problems...) }

func (c *setChecker) skills() {
	for _, name := range sortedKeys(c.set.Agents) {
		a := c.set.Agents[name]
		for _, skill := range a.Skills {
			if !c.set.Skills[skill.Value] {
				c.problems = append(c.problems, Problem{File: a.File, Line: skill.Line,
					Message: fmt.Sprintf("unknown skill %q, expected %s/%s/%s", skill.Value, skillsDir, skill.Value, skillFile)})
			}
		}
	}
}

// callStages returns the stages that call an existing, readable workflow.
func (c *setChecker) callStages(w *Workflow) []*Stage {
	var out []*Stage
	for _, name := range w.Order {
		st := w.Stages[name]
		if st.Workflow != nil && c.set.Workflows[st.Workflow.Name.Value] != nil && !c.set.broken[st.Workflow.Name.Value] {
			out = append(out, st)
		}
	}
	return out
}

func (c *setChecker) callers(name string) []string {
	var out []string
	for _, from := range sortedKeys(c.set.Workflows) {
		if slices.ContainsFunc(c.callStages(c.set.Workflows[from]), func(st *Stage) bool { return st.Workflow.Name.Value == name }) {
			out = append(out, from)
		}
	}
	return out
}

// callOrder lists callers before the workflows they call and reports cycles.
func (c *setChecker) callOrder(names []string) (order []string, acyclic bool) {
	const open, done = 1, 2
	state := map[string]int{}
	acyclic = true
	var path []string
	var walk func(string)
	walk = func(name string) {
		state[name] = open
		path = append(path, name)
		for _, st := range c.callStages(c.set.Workflows[name]) {
			to := st.Workflow.Name.Value
			switch state[to] {
			case open:
				acyclic = false
				ch := c.on(c.set.Workflows[name])
				cycle := append(slices.Clone(path[slices.Index(path, to):]), to)
				ch.errorf(st.Workflow.Name.Line, "workflows call each other in a circle: %s", strings.Join(cycle, " → "))
				c.add(ch)
			case 0:
				walk(to)
			}
		}
		path = path[:len(path)-1]
		state[name] = done
		order = append(order, name)
	}
	for _, name := range names {
		if state[name] == 0 {
			walk(name)
		}
	}
	slices.Reverse(order)
	return order, acyclic
}

// scopes checks the expressions, callers first, so that a workflow knows
// whether it can be called without a ticket.
func (c *setChecker) scopes(order []string, checked map[string]*checker, acyclic bool) {
	calledWithout := map[string]string{} // workflow -> caller without ticket
	for _, name := range order {
		ch := checked[name]
		if ch == nil {
			continue
		}
		w := c.set.Workflows[name]
		caller, noTicket := calledWithout[name]
		code, ps := checkScopesFrom(c.set, w, scopeStart{noTicket: noTicket && acyclic, caller: caller, incomplete: HasErrors(ch.problems)})
		c.code[name] = code
		c.problems = append(c.problems, ps...)
		for _, st := range c.callStages(w) {
			if to := st.Workflow.Name.Value; code.noTicket[st.Name] && calledWithout[to] == "" {
				calledWithout[to] = name
			}
		}
	}
}

func (c *setChecker) depth(order []string) {
	depth := map[string]int{}
	for _, name := range order {
		w := c.set.Workflows[name]
		for _, st := range c.callStages(w) {
			to := st.Workflow.Name.Value
			depth[to] = max(depth[to], depth[name]+1)
			if depth[to] == maxCallDepth+1 {
				ch := c.on(w)
				ch.errorf(st.Workflow.Name.Line, "more than %d levels of called workflows", maxCallDepth)
				c.add(ch)
			}
		}
	}
}

// repos warns about stages that need code before any repo is selected.
func (c *setChecker) repos(order []string) {
	unselected := map[string]bool{}
	for _, name := range order {
		w := c.set.Workflows[name]
		for _, t := range w.Triggers {
			// Runs from a pull request take the repos of that pull request.
			unselected[name] = unselected[name] || !strings.HasPrefix(t.Event.Value, "pr.")
		}
		if !unselected[name] || len(w.Repos) > 0 {
			continue
		}
		ch := c.on(w)
		for _, stage := range w.Order {
			st := w.Stages[stage]
			if st.needsRepos() && len(ch.problems) == 0 { // once per workflow is enough
				ch.warnf(st.Line, "stage %q needs repos unless the project has exactly one", stage)
			}
		}
		c.add(ch)
		for _, st := range c.callStages(w) {
			if st.Workflow.Repos.Value == "" {
				unselected[st.Workflow.Name.Value] = true
			}
		}
	}
}

func (st *Stage) needsRepos() bool {
	agent := func(a *AgentStep) bool {
		return a != nil && a.Access.Value != AccessNone && a.Repos.Value != ReposAll
	}
	return agent(st.Agent) || st.Run != nil || st.Action != nil && st.Action.Name.Value == "pr.open" ||
		slices.ContainsFunc(st.Parallel, func(b Branch) bool { return b.Run != nil || agent(b.Agent) })
}

// anyone allows "allow: anyone" only where nobody can cause cost or changes
// to code.
func (c *setChecker) anyone(w *Workflow) {
	ch := c.on(w)
	report := func(line int, among map[string]bool) {
		if at, stage := c.costly(among); at != "" {
			ch.errorf(line, "allow: anyone is not possible, workflow %q stage %q runs an agent or a container, or opens or merges pull requests", at, stage)
		}
	}
	for _, t := range w.Triggers {
		if t.Allow != nil && t.Allow.Anyone {
			report(t.Line, c.reachable(w.Name))
		}
	}
	for _, name := range w.Order {
		if st := w.Stages[name]; st.Wait != nil {
			for _, e := range st.Wait.On {
				if e.Allow != nil && e.Allow.Anyone {
					report(e.Line, c.connected(w.Name)) // the callers go on, too
				}
			}
		}
	}
	c.add(ch)
}

func (c *setChecker) costly(among map[string]bool) (workflow, stage string) {
	for _, name := range sortedKeys(among) {
		w := c.set.Workflows[name]
		for _, stage := range w.Order {
			st := w.Stages[stage]
			if st.Agent != nil || st.Run != nil || st.Parallel != nil ||
				st.Action != nil && slices.Contains([]string{"pr.open", "pr.merge"}, st.Action.Name.Value) {
				return name, stage
			}
		}
	}
	return "", ""
}

// reachable returns the workflow and everything it calls.
func (c *setChecker) reachable(name string) map[string]bool {
	seen := map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		for _, st := range c.callStages(c.set.Workflows[name]) {
			walk(st.Workflow.Name.Value)
		}
	}
	walk(name)
	return seen
}

// connected returns every workflow of any run the named one can be part of.
func (c *setChecker) connected(name string) map[string]bool {
	out := map[string]bool{}
	for from := range c.set.Workflows {
		if part := c.reachable(from); part[name] {
			for n := range part {
				out[n] = true
			}
		}
	}
	return out
}

func (c *setChecker) calls(w *Workflow) {
	ch := c.on(w)
	for _, k := range sortedKeys(w.Inputs) {
		if in := w.Inputs[k]; in.Required && len(w.Triggers) > 0 {
			ch.errorf(in.Line, "input %q needs a default, triggers cannot set it", k)
		}
	}
	if len(w.Triggers) == 0 && len(c.callers(w.Name)) == 0 && !c.set.partial {
		ch.warnf(1, "never started: no triggers and no workflow calls it")
	}
	for _, st := range c.callStages(w) {
		to := st.Workflow.Name.Value
		if code := c.code[to]; code != nil && code.usesEvent {
			ch.errorf(st.Workflow.Name.Line, "workflow %q reads event in its stages and cannot be called, pass the values via with", to)
		}
	}
	c.add(ch)
}

// shadowed warns about triggers that never get their turn: the first match
// wins, in the order of file names and triggers.
func (c *setChecker) shadowed(names []string) {
	type place struct {
		w *Workflow
		t Trigger
	}
	var earlier []place
	for _, name := range names {
		w := c.set.Workflows[name]
		ch := c.on(w)
		for _, t := range w.Triggers {
			if t.Event.Value == "" || t.Allow == nil {
				continue
			}
			i := slices.IndexFunc(earlier, func(p place) bool { return p.t.shadows(t) })
			if i >= 0 {
				p := earlier[i]
				ch.warnf(t.Line, "%s may never start this, %s:%d comes first with the same or no condition", t.Event.Value, p.w.File, p.t.Line)
			}
			earlier = append(earlier, place{w, t})
		}
		c.add(ch)
	}
}

func (t Trigger) shadows(later Trigger) bool {
	if t.Event.Value != later.Event.Value {
		return false
	}
	if cond := strings.TrimSpace(t.If.Value); cond != "" && cond != strings.TrimSpace(later.If.Value) {
		return false
	}
	return t.Allow.Anyone || slices.ContainsFunc(t.Allow.Groups, func(g string) bool { return slices.Contains(later.Allow.Groups, g) })
}
