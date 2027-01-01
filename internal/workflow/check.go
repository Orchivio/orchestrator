package workflow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // time zones on machines and images without a database

	"github.com/robfig/cron/v3"
)

const minBranches = 2

var cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// checker collects the problems of one workflow.
type checker struct {
	set      *Set
	w        *Workflow
	problems []Problem
	// unusable is set if the expressions cannot be checked because the types
	// of events or results are unknown.
	unusable bool
}

func (c *checker) report(sev Severity, line int, format string, args ...any) {
	c.problems = append(c.problems, Problem{File: c.w.File, Line: line, Severity: sev, Message: fmt.Sprintf(format, args...)})
}

func (c *checker) errorf(line int, format string, args ...any) {
	c.report(Error, line, format, args...)
}

func (c *checker) warnf(line int, format string, args ...any) {
	c.report(Warning, line, format, args...)
}

// checkStructure checks everything that needs neither expressions nor other
// workflows.
func checkStructure(s *Set, w *Workflow) []Problem {
	return newStructureCheck(s, w).problems
}

func newStructureCheck(s *Set, w *Workflow) *checker {
	c := &checker{set: s, w: w}
	for _, t := range w.Triggers {
		c.trigger(t)
	}
	for _, name := range w.Order {
		c.stage(w.Stages[name])
	}
	c.graph()
	return c
}

func (c *checker) trigger(t Trigger) {
	if t.Cron.Value == "" {
		c.event(t.Event)
		if t.Allow == nil {
			c.errorf(t.Line, "allow is required: name the groups that may trigger this")
		}
		return
	}
	if t.Allow != nil {
		c.errorf(t.Line, "cron has no person, remove allow")
	}
	if t.If.Value != "" {
		c.errorf(t.If.Line, "if needs event")
	}
	if _, err := parseCron(t.Cron.Value); err != nil {
		c.errorf(t.Cron.Line, `invalid cron %q, use five fields like "0 3 * * 1"`, t.Cron.Value)
	}
	if zone := t.Timezone.Value; zone != "" {
		if _, err := time.LoadLocation(zone); err != nil || zone == "Local" {
			c.errorf(t.Timezone.Line, "unknown timezone %q", zone)
		}
	}
}

// parseCron refuses a zone prefix, which has its own field and makes the
// library panic if nothing follows.
func parseCron(spec string) (cron.Schedule, error) {
	if strings.Contains(spec, "TZ=") {
		return nil, errors.New("use timezone instead of a prefix")
	}
	return cronParser.Parse(spec)
}

func (c *checker) event(e Text) {
	if _, ok := events[e.Value]; !ok || e.Value == cronEvent {
		names := slices.DeleteFunc(sortedKeys(events), func(n string) bool { return n == cronEvent })
		c.unusable = true
		c.errorf(e.Line, "unknown event %q, known: %s", e.Value, strings.Join(names, ", "))
	}
}

func (c *checker) stage(st *Stage) {
	switch {
	case st.Agent != nil:
		c.agent(st.Agent)
	case st.Run != nil:
		c.run(st.Run)
	case st.Action != nil:
		c.action(st.Action.Name)
	case st.Workflow != nil:
		c.forEach(st.Workflow.ForEach)
	case st.Parallel != nil:
		c.parallel(st)
	case st.Wait != nil:
		c.wait(st)
	}
	if st.Wait == nil {
		c.next(st)
	}
	for _, e := range st.outEdges() {
		c.edge(e)
	}
}

func (c *checker) agent(a *AgentStep) {
	c.access(a)
	if a.Check && a.Result != nil {
		c.errorf(a.Agent.Line, "check and result exclude each other: check has a fixed result")
	}
	for _, f := range []string{"changedFiles", "text"} {
		if s := a.Result[f]; s != nil {
			c.errorf(s.Line, "result field %q is reserved", f)
		}
	}
	switch {
	case a.Repos.Value == "":
	case a.Repos.Value != ReposAll:
		c.errorf(a.Repos.Line, "repos of an agent can only be %q", ReposAll)
	case a.Access.Value != AccessRead:
		c.errorf(a.Repos.Line, "repos: all needs access: read")
	}
}

// access checks the stage against the limit its agent sets.
func (c *checker) access(a *AgentStep) {
	def := c.set.Agents[a.Agent.Value]
	c.unusable = c.unusable || a.Access.Value == "" // the fields of the result depend on it
	switch {
	case def == nil:
		c.errorf(a.Agent.Line, "unknown agent %q, expected %s/%s.yaml", a.Agent.Value, agentsDir, a.Agent.Value)
	case def.broken:
	case a.Access.Value == "":
		c.errorf(a.Agent.Line, "access is required, neither this stage nor %s sets it", def.File)
	case def.Access.Value != "" && slices.Index(accessLevels, a.Access.Value) > slices.Index(accessLevels, def.Access.Value):
		c.errorf(a.Access.Line, "access: %s is more than %s allows (%s)", a.Access.Value, def.File, def.Access.Value)
	}
}

func (c *checker) run(r *RunStep) {
	if (r.Use.Value == "") == (r.Commands == nil) {
		c.errorf(r.Line, "run has either use or commands")
		return
	}
	if r.With != nil && r.Use.Value == "" {
		c.errorf(r.Line, "with needs use, commands take env")
	}
	if r.Env != nil && r.Use.Value != "" {
		c.errorf(r.Line, "env needs commands, use takes with")
	}
	for _, t := range []Text{r.Image, r.Use, r.Repo} {
		if strings.Contains(t.Value, templateOpen) {
			c.errorf(t.Line, "%s }} is not supported for image, use and repo", templateOpen)
		}
	}
	for _, cmd := range r.Commands {
		if strings.Contains(cmd.Value, templateOpen) {
			c.errorf(cmd.Line, "%s }} is not allowed in commands, pass the value via env", templateOpen)
		}
	}
}

func (c *checker) action(name Text) {
	if _, ok := actions[name.Value]; ok {
		return
	}
	c.unusable = true
	prefix, _, _ := strings.Cut(name.Value, ".")
	if slices.Contains(builtinPrefixes, prefix) || !strings.Contains(name.Value, ".") {
		c.errorf(name.Line, "unknown action %q, known: %s", name.Value, strings.Join(sortedKeys(actions), ", "))
		return
	}
	c.errorf(name.Line, "actions of plugins are not supported yet: %q", name.Value)
}

func (c *checker) forEach(f *ForEach) {
	if f == nil {
		return
	}
	before := len(c.problems)
	defer func() { c.unusable = c.unusable || len(c.problems) > before }()
	switch as := f.As.Value; {
	case as == "" || f.Key.Value == "" || f.MaxItems == 0:
		c.errorf(f.List.Line, "forEach needs as, key and maxItems")
	case !identPattern.MatchString(as) || slices.Contains(reservedWords, as):
		c.errorf(f.As.Line, "invalid name %q, use letters, digits and _", as)
	case slices.Contains(scopeNames, as):
		c.errorf(f.As.Line, "name %q is taken", as)
	}
}

func (c *checker) parallel(st *Stage) {
	if len(st.Parallel) < minBranches {
		c.unusable = c.unusable || len(st.Parallel) == 0
		c.errorf(st.Line, "parallel needs at least two branches")
	}
	for _, b := range st.Parallel {
		if b.Run != nil {
			c.run(b.Run)
			continue
		}
		c.agent(b.Agent)
		if s := b.Agent.Result[branchName]; s != nil {
			c.errorf(s.Line, "result field %q is reserved in parallel branches", branchName)
		}
		if b.Agent.Access.Value == AccessWrite {
			c.errorf(b.Line, "parallel branch %q must not write", b.Name)
		}
	}
}

func (c *checker) wait(st *Stage) {
	if len(st.Next) > 0 {
		c.unusable = true
		c.errorf(st.Line, "waitFor and next exclude each other")
	}
	for _, e := range st.Wait.On {
		c.event(e.Event)
	}
	hasTimeout, hasTarget := st.Wait.Timeout > 0, st.Wait.OnTimeout.Value != ""
	switch {
	case hasTimeout != hasTarget:
		c.errorf(st.Line, "timeout and onTimeout need each other")
	case !hasTimeout:
		c.warnf(st.Line, "stage %q waits without a time limit", st.Name)
	}
	if hasTarget {
		c.target(st.Wait.OnTimeout)
	}
}

func (c *checker) next(st *Stage) {
	if len(st.Next) == 0 {
		c.errorf(st.Line, "next is required, use next: [{ else: end }] to finish")
		return
	}
	hasElse := false
	for i, e := range st.Next {
		hasElse = hasElse || e.Else
		if e.Else && i < len(st.Next)-1 {
			c.errorf(e.Line, "else must be the last entry of next")
		}
	}
	if !hasElse {
		c.warnf(st.Line, "stage %q has no else, the run fails if no condition matches", st.Name)
	}
}

func (c *checker) edge(e *Edge) {
	c.target(e.To)
	switch exhausted := e.OnExhausted.Value != ""; {
	case e.MaxAttempts > 0 && !exhausted:
		c.errorf(e.Line, "maxAttempts needs onExhausted")
	case e.MaxAttempts == 0 && exhausted:
		c.errorf(e.Line, "onExhausted needs maxAttempts")
	case exhausted:
		c.target(e.OnExhausted)
	}
}

func (c *checker) target(t Text) {
	if !isFixedTarget(t.Value) && c.w.Stages[t.Value] == nil {
		c.errorf(t.Line, "unknown stage %q", t.Value)
	}
}

func (c *checker) graph() {
	paths, lines := c.w.unboundedCycles()
	for i, p := range paths {
		c.errorf(lines[i], "%s can repeat forever, one of these steps needs maxAttempts", strings.Join(p, " → "))
	}
	if c.w.Stages[c.w.Start.Value] == nil {
		c.errorf(c.w.Start.Line, "unknown stage %q", c.w.Start.Value)
		return
	}
	reached := c.w.reach(c.w.Start.Value, anyLink)
	for _, name := range c.w.Order {
		if !reached[name] {
			c.errorf(c.w.Stages[name].Line, "stage %q is unreachable", name)
		}
	}
}
