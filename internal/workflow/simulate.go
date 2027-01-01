package workflow

import (
	"errors"
	"fmt"
	"maps"
	"strings"
)

// Limits of one main run, called workflows included.
const (
	maxAgentStarts = 30
	maxStages      = 200
)

// Outcomes of a simulation besides the fixed targets.
const (
	OutcomeNotStarted = "not started"
	OutcomeWaiting    = "waiting"
)

const examplePR = "https://example.invalid/pr/1"

// Trace is the way a simulated run took.
type Trace struct {
	Steps           []Step
	Outcome, Reason string
}

// Step is one finished stage, or a remark if Note is set. A stage that calls
// a workflow comes after the stages of that workflow.
type Step struct {
	Path          string // e.g. "feature/build/test" or "update[lodash]/test"
	Visit         int
	Text          string // prompt or text of the action
	Condition, To string
	Note          string
}

// stop ends a run early with an outcome; other errors are mistakes in the case.
type stop struct{ outcome, reason string }

func (s *stop) Error() string { return s.reason }

func failf(format string, args ...any) error {
	return &stop{TargetFail, fmt.Sprintf(format, args...)}
}

type simulation struct {
	p       *Program
	c       *Case
	trace   *Trace
	starter *Allow
	ticket  map[string]any
	visits  map[string]int
	events  map[string]int // consumed events per waiting stage
	agents  int
	stages  int
}

// Simulate walks through a workflow with the results of the case. Nothing is
// executed. The error describes a mistake in the case; a run that would fail
// is an outcome.
func (p *Program) Simulate(workflow string, c *Case) (*Trace, error) {
	w := p.Set.Workflows[workflow]
	if w == nil {
		return nil, fmt.Errorf("unknown workflow %q, known: %s", workflow, strings.Join(sortedKeys(p.Set.Workflows), ", "))
	}
	s := &simulation{p: p, c: c, trace: &Trace{}, ticket: maps.Clone(c.Ticket), visits: map[string]int{}, events: map[string]int{}}
	if err := s.checkPaths(w); err != nil {
		return nil, err
	}
	sc := Scope{}
	if c.Event == nil {
		inputs, err := object(w.Inputs).Normalize(c.Inputs)
		if err != nil {
			return nil, fmt.Errorf("inputs: %w", err)
		}
		sc.Inputs = inputs.(map[string]any)
	} else {
		if events[c.Event.Type].HasTicket && c.Ticket == nil {
			return nil, fmt.Errorf("event %s needs a ticket in the case", c.Event.Type)
		}
		sc.Event = c.Event.Fields
		started, err := s.start(workflow, sc)
		if err != nil || !started {
			return s.finish(err)
		}
		sc.Inputs = object(w.Inputs).Zero().(map[string]any)
	}
	_, err := s.run(w, "", sc)
	return s.finish(err)
}

func (s *simulation) start(workflow string, sc Scope) (bool, error) {
	sc.Ticket = s.ticket
	t, reason, err := s.p.Starts(workflow, s.c.Event.Type, sc, s.c.Event.Groups)
	if err != nil {
		return false, failf("trigger: %v", err)
	}
	if t == nil {
		return false, &stop{OutcomeNotStarted, reason}
	}
	s.starter = t.Allow
	return true, nil
}

func (s *simulation) finish(err error) (*Trace, error) {
	var st *stop
	switch {
	case err == nil:
		s.trace.Outcome = TargetEnd
	case errors.As(err, &st):
		s.trace.Outcome, s.trace.Reason = st.outcome, st.reason
	default:
		return nil, err
	}
	return s.trace, nil
}

func (s *simulation) note(path, format string, args ...any) {
	s.trace.Steps = append(s.trace.Steps, Step{Path: path, Visit: s.visits[path], Note: fmt.Sprintf(format, args...)})
}

// run walks one workflow to its end and returns the last result.
func (s *simulation) run(w *Workflow, prefix string, sc Scope) (any, error) {
	used := map[string]int{}
	sc.Stages = map[string]any{}
	name := w.Start.Value
	var given map[string]any
	for {
		st := w.Stages[name]
		path := prefix + name
		if s.stages++; s.stages > maxStages {
			return nil, failf("%s: the limit of %d stages per run is reached", path, maxStages)
		}
		s.visits[path]++
		sc.Ticket, sc.Input = s.ticket, s.p.InputFor(w.Name, name, given)
		var choice Choice
		var text string
		var err error
		if st.Wait != nil {
			choice, err = s.wait(w, st, path, sc, used)
			sc.Result = map[string]any{}
		} else {
			if text, sc.Result, err = s.perform(w, st, path, sc); err == nil {
				sc.Ticket = s.ticket
				choice, err = s.p.Next(w.Name, name, s.finished(st, sc), used)
				err = asFailure(path, err)
			}
		}
		if err != nil {
			return nil, err
		}
		sc = s.finished(st, sc)
		s.trace.Steps = append(s.trace.Steps, Step{Path: path, Visit: s.visits[path], Text: text, Condition: choice.Condition, To: choice.To})
		if !choice.Exhausted {
			used[EdgeKey(name, choice.Edge)]++
		}
		switch choice.To {
		case TargetEnd:
			return sc.Result, nil
		case TargetFail, TargetAsk:
			return nil, &stop{choice.To, reason(w, path, choice, st)}
		}
		name, given = choice.To, choice.Input
	}
}

func reason(w *Workflow, path string, c Choice, st *Stage) string {
	if c.Exhausted {
		return fmt.Sprintf("%s: %s, and %d attempts are used up", path, c.Condition, st.outEdges()[c.Edge].MaxAttempts)
	}
	return fmt.Sprintf("%s: %s (%s:%d)", path, c.Condition, w.File, st.Line)
}

// asFailure turns an evaluation error into the failure it causes in a run.
func asFailure(path string, err error) error {
	if err == nil {
		return nil
	}
	return failf("%s: %v", path, err)
}

// finished records the result of the stage; a pure branch passes on the
// previous one.
func (s *simulation) finished(st *Stage, sc Scope) Scope {
	if st.hasActivity() {
		sc.Stages = maps.Clone(sc.Stages)
		sc.Stages[st.Name] = map[string]any{"result": sc.Result}
	}
	return sc
}

// perform plays the activity of a stage and returns its text and result.
func (s *simulation) perform(w *Workflow, st *Stage, path string, sc Scope) (string, any, error) {
	switch {
	case st.Agent != nil:
		text, err := s.agent(w, st.Agent, path, sc)
		if err != nil {
			return "", nil, err
		}
		result, err := s.result(path, st.Agent.resultSchema())
		return text, result, err
	case st.Run != nil:
		if err := s.container(w, st.Run, path, sc); err != nil {
			return "", nil, err
		}
		result, err := s.result(path, runResult)
		return "", result, err
	case st.Action != nil:
		return s.action(w, st.Action, path, sc)
	case st.Parallel != nil:
		result, err := s.parallel(w, st, path, sc)
		return "", result, err
	case st.Workflow != nil && st.Workflow.ForEach != nil:
		result, err := s.forEach(w, st.Workflow, path, sc)
		return "", result, err
	case st.Workflow != nil:
		result, err := s.call(w, st.Workflow, path, sc, sc.vars())
		return "", result, err
	}
	return "", sc.Result, nil
}

func (s *simulation) agent(w *Workflow, a *AgentStep, path string, sc Scope) (string, error) {
	if s.agents++; s.agents > maxAgentStarts {
		return "", failf("%s: the limit of %d agent starts per run is reached", path, maxAgentStarts)
	}
	v, err := s.p.text(w.Name, &a.Prompt, sc.vars())
	if err != nil {
		return "", asFailure(path, err)
	}
	text, err := render(v)
	return text, asFailure(path, err)
}

func (s *simulation) container(w *Workflow, r *RunStep, path string, sc Scope) error {
	for _, m := range []map[string]Value{r.With, r.Env} {
		if _, err := s.p.values(w.Name, m, sc.vars()); err != nil {
			return asFailure(path, err)
		}
	}
	return nil
}

func (s *simulation) action(w *Workflow, a *ActionStep, path string, sc Scope) (string, any, error) {
	def := actions[a.Name.Value]
	values, err := s.p.values(w.Name, a.With, sc.vars())
	if err == nil {
		_, err = object(def.With).Normalize(values)
	}
	if err != nil {
		return "", nil, asFailure(path, err)
	}
	if status, ok := values["status"].(string); ok && s.ticket != nil {
		s.setStatus(status)
	}
	text, _ := values["text"].(string)
	if _, ok := s.given(path); ok {
		result, err := s.result(path, object(def.Result))
		return text, result, err
	}
	result := object(def.Result).Zero().(map[string]any)
	switch a.Name.Value {
	case "pr.open":
		result["urls"] = []any{examplePR}
	case "pr.merge":
		result["merged"], result["urls"] = true, []any{examplePR}
	}
	return text, result, nil
}

func (s *simulation) setStatus(status string) {
	s.ticket = maps.Clone(s.ticket)
	s.ticket["status"] = status
}

func (s *simulation) parallel(w *Workflow, st *Stage, path string, sc Scope) (any, error) {
	fields := map[string]*Schema{}
	for i := range st.Parallel {
		b := &st.Parallel[i]
		var err error
		if b.Agent != nil {
			_, err = s.agent(w, b.Agent, path+"/"+b.Name, sc)
		} else {
			err = s.container(w, b.Run, path+"/"+b.Name, sc)
		}
		if err != nil {
			return nil, err
		}
		fields[b.Name] = b.resultSchema()
	}
	v, err := s.result(path, object(fields))
	if err != nil {
		return nil, err
	}
	results := []any{}
	for _, b := range st.Parallel {
		r := v.(map[string]any)[b.Name].(map[string]any)
		r[branchName] = b.Name
		results = append(results, r)
	}
	return results, nil
}

// call runs a called workflow, unless the case has a result for the stage.
func (s *simulation) call(w *Workflow, call *WorkflowStep, path string, sc Scope, vars map[string]any) (any, error) {
	target := s.p.Set.Workflows[call.Name.Value]
	if _, err := s.p.text(w.Name, &call.Repos, vars); err != nil {
		return nil, asFailure(path, err)
	}
	values, err := s.p.values(w.Name, call.With, vars)
	var inputs any
	if err == nil {
		inputs, err = object(target.Inputs).Normalize(values)
	}
	if err != nil {
		return nil, asFailure(path, err)
	}
	if _, ok := s.given(path); ok {
		return s.result(path, kind(typeAny))
	}
	return s.run(target, path+"/", Scope{Event: sc.Event, Inputs: inputs.(map[string]any)})
}

func (s *simulation) forEach(w *Workflow, call *WorkflowStep, path string, sc Scope) (any, error) {
	f := call.ForEach
	v, err := s.p.code[w.Name].exprs[&f.List].Eval(sc.vars())
	if err != nil {
		return nil, asFailure(path, err)
	}
	list, ok := v.([]any)
	if !ok {
		return nil, failf("%s: forEach: want a list, got %v", path, v)
	}
	var open *stop // an entry still waits for a person, so the caller does too
	results, seen := []any{}, map[string]bool{}
	for i, item := range list {
		vars := sc.vars()
		vars[f.As.Value] = item
		k, err := s.p.code[w.Name].exprs[&f.Key].Eval(vars)
		if err != nil {
			return nil, asFailure(path, err)
		}
		key, ok := k.(string)
		if !ok || key == "" {
			return nil, failf("%s: key must be a non-empty string, got %v", path, k)
		}
		if seen[key] {
			return nil, fmt.Errorf("%s: key %q appears twice", path, key)
		}
		seen[key] = true
		if i >= f.MaxItems {
			s.note(path, "left out by maxItems: %s", key)
			continue
		}
		entry := fmt.Sprintf("%s[%s]", path, key)
		s.visits[entry]++
		result, err := s.call(w, call, entry, sc, vars)
		var st *stop
		if errors.As(err, &st) && s.stages <= maxStages && s.agents <= maxAgentStarts {
			s.note(entry, "%s: %s", st.outcome, st.reason) // the other entries go on
			if open == nil && st.outcome != TargetFail {
				open = st
			}
		} else if err != nil {
			return nil, err
		} else {
			s.note(entry, "%s", TargetEnd)
		}
		results = append(results, result)
	}
	if open != nil {
		return nil, open
	}
	return results, nil
}

// wait feeds the events of the case to a waiting stage until one matches.
func (s *simulation) wait(w *Workflow, st *Stage, path string, sc Scope, used map[string]int) (Choice, error) {
	list, ok := s.c.Events[path]
	source := path
	if !ok {
		source = withoutEntries(path)
		list = s.c.Events[source]
	}
	for s.events[path] < len(list) {
		e := list[s.events[path]]
		s.events[path]++
		if e.Type == timeoutEvent {
			if st.Wait.Timeout == 0 {
				return Choice{}, fmt.Errorf("events: %q has no timeout", source)
			}
			to := st.Wait.OnTimeout.Value
			after := "no answer after " + shortDuration(st.Wait.Timeout)
			if isFixedTarget(to) && to != TargetEnd {
				return Choice{}, &stop{to, path + ": " + after}
			}
			return Choice{Edge: -1, Condition: after, To: to}, nil
		}
		if e.Type == "ticket.status_changed" && s.ticket != nil {
			s.setStatus(e.Fields["to"].(string))
		}
		sc.Event, sc.Ticket, sc.Result = e.Fields, s.ticket, map[string]any{}
		c, ok, err := s.p.Wake(w.Name, st.Name, s.finished(st, sc), e.Type, e.Groups, s.starter, used)
		if err != nil {
			return Choice{}, asFailure(path, err)
		}
		if ok {
			return c, nil
		}
		s.note(path, "%s did not match, still waiting", e.Type)
	}
	return Choice{}, &stop{OutcomeWaiting, path + " waits for an event, the case has no more"}
}

// withoutEntries removes the [key] parts of a path. A key may contain slashes,
// like a package name, so it ends at a bracket before a slash or the end.
func withoutEntries(path string) string {
	var out strings.Builder
	for {
		before, rest, found := strings.Cut(path, "[")
		out.WriteString(before)
		if !found {
			return out.String()
		}
		if i := strings.Index(rest, "]/"); i >= 0 {
			path = rest[i+1:]
			continue
		}
		return out.String()
	}
}

// given finds the result for a stage: its own path first, then the path that
// counts for every entry of a forEach.
func (s *simulation) given(path string) (CaseResult, bool) {
	if r, ok := s.c.Results[path]; ok {
		return r, true
	}
	r, ok := s.c.Results[withoutEntries(path)]
	return r, ok
}

func (s *simulation) result(path string, schema *Schema) (any, error) {
	r, ok := s.given(path)
	visit := s.visits[path]
	v := r.Every
	if ok && r.PerVisit != nil {
		if ok = visit <= len(r.PerVisit); ok {
			v = r.PerVisit[visit-1]
		}
	}
	if !ok {
		return nil, fmt.Errorf("no result for %q (visit %d)", path, visit)
	}
	n, err := schema.Normalize(v)
	if err != nil {
		return nil, fmt.Errorf("result for %q: %w", path, err)
	}
	return n, nil
}

// checkPaths rejects results and events for stages that do not exist, which
// would otherwise be ignored silently.
func (s *simulation) checkPaths(w *Workflow) error {
	for _, path := range sortedKeys(s.c.Results) {
		if st := s.find(w, path); st == nil || !st.hasActivity() {
			return fmt.Errorf("results: no stage %q that returns a result", path)
		}
	}
	for _, path := range sortedKeys(s.c.Events) {
		if st := s.find(w, path); st == nil || st.Wait == nil {
			return fmt.Errorf("events: %q does not wait for events", path)
		}
		for _, e := range s.c.Events[path] {
			if events[e.Type].HasTicket && s.c.Ticket == nil {
				return fmt.Errorf("events: %q: %s needs a ticket in the case", path, e.Type)
			}
		}
	}
	return nil
}

func (s *simulation) find(w *Workflow, path string) *Stage {
	names := strings.Split(withoutEntries(path), "/")
	for i, name := range names {
		st := w.Stages[name]
		if st == nil || i == len(names)-1 {
			return st
		}
		if st.Workflow == nil {
			return nil
		}
		w = s.p.Set.Workflows[st.Workflow.Name.Value]
	}
	return nil
}
