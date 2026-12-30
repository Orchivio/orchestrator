package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	maxDuration = 365 * 24 * time.Hour
	quoteHint   = "quote values that start with !, like if: '!result.passed'"
)

var (
	identPattern    = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	envPattern      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	daysPattern     = regexp.MustCompile(`^([0-9]{1,3})d$`)
	yamlLinePattern = regexp.MustCompile(`^yaml: line (\d+): `)

	accessLevels   = []string{AccessNone, AccessRead, AccessWrite} // each includes the ones before
	reservedStages = []string{TargetEnd, TargetFail, TargetAsk}
	reservedWords  = []string{"in", "true", "false", "null"} // CEL cannot select these
	schemaTypes    = []string{"string", "integer", "number", "boolean", "array", "repo"}
	activities     = []string{"agent", "run", "action", "workflow", "parallel", "waitFor"}

	// stageFieldNeeds lists the activities a stage field belongs to.
	stageFieldNeeds = map[string][]string{
		"access": {"agent"}, "prompt": {"agent"}, "result": {"agent"}, "check": {"agent"},
		"repos": {"agent", "workflow"}, "with": {"action", "workflow"},
		"forEach": {"workflow"}, "as": {"forEach"}, "key": {"forEach"}, "maxItems": {"forEach"}, "maxParallel": {"forEach"},
		"timeout": {"waitFor"}, "onTimeout": {"waitFor"},
	}
)

// parser collects every problem of a file instead of stopping at the first.
type parser struct {
	file     string
	problems []Problem
}

func (p *parser) errorf(line int, format string, args ...any) {
	p.problems = append(p.problems, Problem{File: p.file, Line: line, Message: fmt.Sprintf(format, args...)})
}

type handlers map[string]func(*yaml.Node)

// ParseWorkflow reads one workflow file. The workflow is nil if the file is
// not even a mapping, and incomplete if there are problems.
func ParseWorkflow(file string, data []byte) (*Workflow, []Problem) {
	p := &parser{file: file}
	w := &Workflow{Name: baseName(file), File: file, Inputs: map[string]*Schema{}, Stages: map[string]*Stage{}}
	root := p.document(data)
	if root == nil {
		return nil, p.problems
	}
	version := Text{Line: root.Line}
	seen := p.fields(root, handlers{
		"apiVersion": func(n *yaml.Node) { version = p.text(n) },
		"triggers":   func(n *yaml.Node) { p.each(n, func(n *yaml.Node) { w.Triggers = append(w.Triggers, p.trigger(n)) }) },
		"inputs":     func(n *yaml.Node) { w.Inputs = p.schemas(n, true) },
		"repos":      func(n *yaml.Node) { p.each(n, func(n *yaml.Node) { w.Repos = append(w.Repos, p.repoRule(n)) }) },
		"start":      func(n *yaml.Node) { w.Start = p.text(n) },
		"stages":     func(n *yaml.Node) { p.stages(n, w) },
	})
	if seen == nil {
		return nil, p.problems
	}
	if version.Value != APIVersion {
		p.errorf(version.Line, "apiVersion must be %q", APIVersion)
	}
	for _, f := range []string{"start", "stages"} {
		if seen[f] == nil {
			p.errorf(root.Line, "%s is required", f)
		}
	}
	sortProblems(p.problems)
	return w, p.problems
}

// ParseAgent reads one agent file. The agent is incomplete if there are
// problems.
func ParseAgent(file string, data []byte) (*Agent, []Problem) {
	p := &parser{file: file}
	a := &Agent{Name: baseName(file), File: file}
	if root := p.document(data); root != nil {
		p.agentFile(root, a)
	}
	a.broken = len(p.problems) > 0
	sortProblems(p.problems)
	return a, p.problems
}

func (p *parser) agentFile(root *yaml.Node, a *Agent) {
	version := Text{Line: root.Line}
	seen := p.fields(root, handlers{
		"apiVersion":   func(n *yaml.Node) { version = p.text(n) },
		"description":  func(n *yaml.Node) { a.Description = p.text(n).Value },
		"model":        func(n *yaml.Node) { a.Model = p.text(n).Value },
		"access":       func(n *yaml.Node) { a.Access = p.access(n) },
		"skills":       func(n *yaml.Node) { a.Skills = p.skills(n) },
		"mcp":          func(n *yaml.Node) { a.MCP = p.mcp(n) },
		"instructions": func(n *yaml.Node) { a.Instructions = p.text(n).Value },
	})
	if seen == nil {
		return
	}
	if version.Value != APIVersion {
		p.errorf(version.Line, "apiVersion must be %q", APIVersion)
	}
	if seen["instructions"] == nil {
		p.errorf(root.Line, "instructions is required")
	}
}

func (p *parser) access(n *yaml.Node) Text {
	t := p.text(n)
	if !slices.Contains(accessLevels, t.Value) {
		p.errorf(t.Line, "access must be none, read or write")
	}
	return t
}

func (p *parser) skills(n *yaml.Node) []Text {
	var out []Text
	p.each(n, func(n *yaml.Node) {
		t := p.text(n)
		if slices.ContainsFunc(out, func(o Text) bool { return o.Value == t.Value }) {
			p.errorf(n.Line, "skill %q is listed twice", t.Value)
		}
		out = append(out, t)
	})
	return out
}

func (p *parser) mcp(n *yaml.Node) map[string]MCPServer {
	out := map[string]MCPServer{}
	p.entries(n, func(key, n *yaml.Node) {
		var m MCPServer
		seen := p.fields(n, handlers{"tools": func(n *yaml.Node) {
			switch {
			case n.Kind == yaml.ScalarNode && n.Value == "all":
				m.AllTools = true
			case n.Kind != yaml.SequenceNode || len(n.Content) == 0:
				p.errorf(n.Line, `tools must be a list of tools or "all"`)
			default:
				m.Tools = p.names(n)
			}
		}})
		if seen != nil && seen["tools"] == nil {
			p.errorf(key.Line, "tools is required")
		}
		out[key.Value] = m
	})
	return out
}

func baseName(file string) string {
	base := path.Base(file)
	return strings.TrimSuffix(base, path.Ext(base))
}

// document returns the root node of the only YAML document, or nil after
// reporting why there is none.
func (p *parser) document(data []byte) *yaml.Node {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			p.errorf(1, "file is empty")
		} else {
			p.yamlError(err)
		}
		return nil
	}
	var second yaml.Node
	if err := dec.Decode(&second); err == nil {
		p.errorf(1, "only one YAML document per file is supported")
		return nil
	} else if !errors.Is(err, io.EOF) {
		p.yamlError(err)
		return nil
	}
	if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
		p.errorf(1, "file is empty")
		return nil
	}
	if n := findNode(&doc, func(n *yaml.Node) bool { return n.Anchor != "" || n.Kind == yaml.AliasNode }); n != nil {
		p.errorf(n.Line, "anchors and aliases are not supported")
		return nil
	}
	// if: ! x would arrive as x: YAML takes the ! for a tag, and the library
	// keeps no trace of a lone one. So look at the text where the value starts.
	src := strings.Split(string(data), "\n")
	if n := findNode(&doc, func(n *yaml.Node) bool { return n.Style&yaml.TaggedStyle != 0 || startsWithTag(src, n) }); n != nil {
		p.errorf(n.Line, "%s", quoteHint)
		return nil
	}
	return doc.Content[0]
}

func (p *parser) yamlError(err error) {
	msg, line := err.Error(), 1
	if m := yamlLinePattern.FindStringSubmatch(msg); m != nil {
		line, _ = strconv.Atoi(m[1])
		msg = strings.TrimPrefix(msg, m[0])
	}
	if strings.Contains(msg, "did not find expected whitespace or line break") { // a tag like !(x)
		msg = quoteHint
	}
	p.errorf(line, "%s", strings.TrimPrefix(msg, "yaml: "))
}

func startsWithTag(src []string, n *yaml.Node) bool {
	if n.Line < 1 || n.Line > len(src) {
		return false
	}
	line := []rune(src[n.Line-1])
	return n.Column >= 1 && n.Column <= len(line) && line[n.Column-1] == '!'
}

func findNode(n *yaml.Node, match func(*yaml.Node) bool) *yaml.Node {
	if match(n) {
		return n
	}
	for _, c := range n.Content {
		if found := findNode(c, match); found != nil {
			return found
		}
	}
	return nil
}

// fields calls the handler of every key and reports unknown and duplicate
// keys. It returns the key nodes, or nil if n is not a mapping.
func (p *parser) fields(n *yaml.Node, hs handlers) map[string]*yaml.Node {
	return p.entries(n, func(key, value *yaml.Node) {
		if h, ok := hs[key.Value]; ok {
			h(value)
			return
		}
		p.errorf(key.Line, "unknown field %q", key.Value)
	})
}

func (p *parser) entries(n *yaml.Node, f func(key, value *yaml.Node)) map[string]*yaml.Node {
	if n.Kind != yaml.MappingNode {
		p.errorf(n.Line, "must be a mapping")
		return nil
	}
	seen := make(map[string]*yaml.Node, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		key := n.Content[i]
		if key.Kind != yaml.ScalarNode {
			p.errorf(key.Line, "field names must be plain text")
			continue
		}
		if seen[key.Value] != nil {
			p.errorf(key.Line, "duplicate field %q", key.Value)
			continue
		}
		seen[key.Value] = key
		f(key, n.Content[i+1])
	}
	return seen
}

func (p *parser) each(n *yaml.Node, f func(*yaml.Node)) {
	if n.Kind != yaml.SequenceNode {
		p.errorf(n.Line, "must be a list")
		return
	}
	for _, c := range n.Content {
		f(c)
	}
}

func (p *parser) text(n *yaml.Node) Text {
	t := Text{Value: n.Value, Line: contentLine(n)}
	if n.Kind != yaml.ScalarNode || n.Tag == "!!null" || strings.TrimSpace(n.Value) == "" {
		p.errorf(n.Line, "must be a non-empty text")
	}
	return t
}

// contentLine is one below the node for | and > blocks.
func contentLine(n *yaml.Node) int {
	if n.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 {
		return n.Line + 1
	}
	return n.Line
}

func (p *parser) boolean(n *yaml.Node) bool {
	var b bool
	if n.Tag != "!!bool" || n.Decode(&b) != nil {
		p.errorf(n.Line, "must be true or false")
	}
	return b
}

func (p *parser) count(n *yaml.Node) int {
	var i int
	if n.Tag != "!!int" || n.Decode(&i) != nil || i < 1 {
		p.errorf(n.Line, "must be a whole number of at least 1")
		return 1
	}
	return i
}

func (p *parser) duration(n *yaml.Node) time.Duration {
	var d time.Duration
	var err error
	if m := daysPattern.FindStringSubmatch(n.Value); m != nil {
		days, _ := strconv.Atoi(m[1])
		d = time.Duration(days) * 24 * time.Hour
	} else {
		d, err = time.ParseDuration(n.Value)
	}
	if n.Kind != yaml.ScalarNode || err != nil || d <= 0 || d > maxDuration {
		p.errorf(n.Line, "invalid duration %q, use e.g. 20m, 2h or 14d (at most 365d)", n.Value)
		return 0
	}
	return d
}

func (p *parser) allow(n *yaml.Node) *Allow {
	if n.Kind == yaml.ScalarNode && n.Value == "anyone" {
		return &Allow{Anyone: true}
	}
	if n.Kind != yaml.SequenceNode || len(n.Content) == 0 {
		p.errorf(n.Line, `allow must be a list of groups or "anyone"`)
		return &Allow{}
	}
	a := &Allow{}
	p.each(n, func(n *yaml.Node) { a.Groups = append(a.Groups, p.text(n).Value) })
	return a
}

func (p *parser) trigger(n *yaml.Node) Trigger {
	t := Trigger{Line: n.Line}
	seen := p.fields(n, handlers{
		"event":    func(n *yaml.Node) { t.Event = p.text(n) },
		"if":       func(n *yaml.Node) { t.If = p.text(n) },
		"cron":     func(n *yaml.Node) { t.Cron = p.text(n) },
		"timezone": func(n *yaml.Node) { t.Timezone = p.text(n) },
		"allow":    func(n *yaml.Node) { t.Allow = p.allow(n) },
	})
	if seen == nil {
		return t
	}
	if (seen["event"] == nil) == (seen["cron"] == nil) {
		p.errorf(n.Line, "a trigger has either event or cron")
	} else if seen["cron"] == nil && seen["timezone"] != nil {
		p.errorf(seen["timezone"].Line, "timezone needs cron")
	}
	return t
}

func (p *parser) repoRule(n *yaml.Node) RepoRule {
	r := RepoRule{Line: n.Line}
	seen := p.fields(n, handlers{
		"repo": func(n *yaml.Node) { r.Repo = p.text(n) },
		"if":   func(n *yaml.Node) { r.If = p.text(n) },
		"else": func(n *yaml.Node) { r.Else = p.text(n) },
	})
	if seen != nil && ((seen["repo"] == nil) == (seen["else"] == nil) || seen["else"] != nil && seen["if"] != nil) {
		p.errorf(n.Line, "a rule has either repo or else, and if only with repo")
	}
	return r
}

func (p *parser) schemas(n *yaml.Node, allowDefault bool) map[string]*Schema {
	out := map[string]*Schema{}
	p.entries(n, func(key, value *yaml.Node) {
		p.fieldName(key)
		out[key.Value] = p.schema(value, allowDefault)
	})
	return out
}

func (p *parser) fieldName(key *yaml.Node) {
	if !identPattern.MatchString(key.Value) {
		p.errorf(key.Line, "invalid name %q, use letters, digits and _", key.Value)
	} else if slices.Contains(reservedWords, key.Value) {
		p.errorf(key.Line, "name %q is reserved", key.Value)
	}
}

func (p *parser) schema(n *yaml.Node, allowDefault bool) *Schema {
	s := &Schema{Line: n.Line, Required: true}
	var def *yaml.Node
	hs := handlers{
		"type":  func(n *yaml.Node) { s.Type = p.text(n).Value },
		"enum":  func(n *yaml.Node) { p.each(n, func(n *yaml.Node) { s.Enum = append(s.Enum, p.text(n).Value) }) },
		"items": func(n *yaml.Node) { s.Items = p.items(n) },
	}
	if allowDefault {
		hs["default"] = func(n *yaml.Node) { def = n }
	}
	seen := p.fields(n, hs)
	if seen == nil {
		return s
	}
	switch {
	case !slices.Contains(schemaTypes, s.Type):
		p.errorf(n.Line, "unknown type %q, use one of %s", s.Type, strings.Join(schemaTypes, ", "))
	case s.Type == "array" && s.Items == nil:
		p.errorf(n.Line, "array needs items")
	case s.Type != "array" && s.Items != nil:
		p.errorf(n.Line, "items needs type array")
	case s.Type != "string" && s.Enum != nil:
		p.errorf(n.Line, "enum needs type string")
	}
	if def != nil {
		s.Required = false
		v, err := s.Normalize(p.literal(def))
		if err != nil {
			p.errorf(def.Line, "default: %v", err)
		}
		s.Default = v
	}
	return s
}

// items is either a schema itself or the fields of an object.
func (p *parser) items(n *yaml.Node) *Schema {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "type" && n.Content[i+1].Kind == yaml.ScalarNode {
				return p.schema(n, false)
			}
		}
	}
	return &Schema{Type: typeObject, Fields: p.schemas(n, false), Required: true, Line: n.Line}
}

// literal decodes a node to plain values with int64 for whole numbers.
func (p *parser) literal(n *yaml.Node) any {
	var v any
	if err := n.Decode(&v); err != nil {
		p.yamlError(err)
	}
	return normalize(v)
}

// normalize maps every number to int64 or float64, as expressions expect.
func normalize(v any) any {
	switch x := v.(type) {
	case int:
		return int64(x)
	case uint64:
		return float64(x)
	case []any:
		for i := range x {
			x[i] = normalize(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = normalize(x[k])
		}
	}
	return v
}

func (p *parser) values(n *yaml.Node) map[string]Value {
	out := map[string]Value{}
	p.entries(n, func(key, n *yaml.Node) {
		if !envPattern.MatchString(key.Value) {
			p.errorf(key.Line, "invalid name %q, use letters, digits and _", key.Value)
		}
		v := Value{Line: n.Line}
		switch {
		case n.Kind != yaml.ScalarNode:
			if t := findNode(n, func(n *yaml.Node) bool { return n.Kind == yaml.ScalarNode && strings.Contains(n.Value, templateOpen) }); t != nil {
				p.errorf(t.Line, "${{ }} is not supported inside lists and mappings")
			}
			v.Literal = p.literal(n)
		case slices.Contains([]string{"!!bool", "!!int", "!!float", "!!null"}, n.Tag):
			v.Literal = p.literal(n)
		default:
			v.Text = &Text{Value: n.Value, Line: contentLine(n)}
		}
		out[key.Value] = v
	})
	return out
}

func (p *parser) stages(n *yaml.Node, w *Workflow) {
	p.entries(n, func(key, value *yaml.Node) {
		p.fieldName(key)
		if slices.Contains(reservedStages, key.Value) {
			p.errorf(key.Line, "name %q is reserved", key.Value)
		}
		w.Stages[key.Value] = p.stage(key, value)
		w.Order = append(w.Order, key.Value)
	})
}

func (p *parser) stage(key, n *yaml.Node) *Stage {
	st := &Stage{Name: key.Value, Line: key.Line}
	agent, action, call, wait, each := &AgentStep{}, &ActionStep{}, &WorkflowStep{}, &WaitStep{}, &ForEach{MaxParallel: 1}
	var repos Text
	var with map[string]Value
	hs := p.agentHandlers(agent)
	hs["repos"] = func(n *yaml.Node) { repos = p.text(n) }
	hs["run"] = func(n *yaml.Node) { st.Run = p.run(n) }
	hs["action"] = func(n *yaml.Node) { action.Name = p.text(n) }
	hs["workflow"] = func(n *yaml.Node) { call.Name = p.text(n) }
	hs["with"] = func(n *yaml.Node) { with = p.values(n) }
	hs["forEach"] = func(n *yaml.Node) { each.List = p.text(n) }
	hs["as"] = func(n *yaml.Node) { each.As = p.text(n) }
	hs["key"] = func(n *yaml.Node) { each.Key = p.text(n) }
	hs["maxItems"] = func(n *yaml.Node) { each.MaxItems = p.count(n) }
	hs["maxParallel"] = func(n *yaml.Node) { each.MaxParallel = p.count(n) }
	hs["parallel"] = func(n *yaml.Node) { st.Parallel = p.branches(n) }
	hs["waitFor"] = func(n *yaml.Node) {
		p.each(n, func(n *yaml.Node) { wait.On = append(wait.On, p.waitEdge(n)) })
		if len(wait.On) == 0 {
			p.errorf(n.Line, "waitFor must not be empty")
		}
	}
	hs["timeout"] = func(n *yaml.Node) { wait.Timeout = p.duration(n) }
	hs["onTimeout"] = func(n *yaml.Node) { wait.OnTimeout = p.text(n) }
	hs["next"] = func(n *yaml.Node) { p.each(n, func(n *yaml.Node) { st.Next = append(st.Next, p.edge(n)) }) }
	seen := p.fields(n, hs)
	if seen == nil || !p.stageShape(st, seen) {
		return st
	}
	switch {
	case seen["agent"] != nil:
		agent.Repos = repos
		st.Agent = agent
		p.agentShape(agent, seen)
	case seen["action"] != nil:
		action.With = with
		st.Action = action
	case seen["workflow"] != nil:
		call.With, call.Repos = with, repos
		if seen["forEach"] != nil {
			call.ForEach = each
		}
		st.Workflow = call
	case seen["waitFor"] != nil:
		st.Wait = wait
	}
	return st
}

// stageShape reports activities and fields that do not belong together.
func (p *parser) stageShape(st *Stage, seen map[string]*yaml.Node) bool {
	n := 0
	for _, a := range activities {
		if seen[a] != nil {
			n++
		}
	}
	if n > 1 {
		p.errorf(st.Line, "a stage has only one of %s", strings.Join(activities, ", "))
		return false
	}
	for name, key := range seen {
		needs := stageFieldNeeds[name]
		if needs != nil && !slices.ContainsFunc(needs, func(f string) bool { return seen[f] != nil }) {
			p.errorf(key.Line, "%s needs %s", name, strings.Join(needs, " or "))
		}
	}
	return true
}

func (p *parser) agentHandlers(a *AgentStep) handlers {
	return handlers{
		"agent":  func(n *yaml.Node) { a.Agent = p.text(n) },
		"access": func(n *yaml.Node) { a.Access = p.access(n) },
		"prompt": func(n *yaml.Node) { a.Prompt = p.text(n) },
		"result": func(n *yaml.Node) { a.Result = p.schemas(n, false) },
		"check":  func(n *yaml.Node) { a.Check = p.boolean(n) },
	}
}

func (p *parser) agentShape(a *AgentStep, seen map[string]*yaml.Node) {
	if seen["prompt"] == nil && !a.Check { // a check has a built-in task: review the change
		p.errorf(seen["agent"].Line, "prompt is required")
	}
}

func (p *parser) run(n *yaml.Node) *RunStep {
	r := &RunStep{Line: n.Line}
	p.fields(n, handlers{
		"image": func(n *yaml.Node) { r.Image = p.text(n) },
		"use":   func(n *yaml.Node) { r.Use = p.text(n) },
		"repo":  func(n *yaml.Node) { r.Repo = p.text(n) },
		"commands": func(n *yaml.Node) {
			p.each(n, func(n *yaml.Node) { r.Commands = append(r.Commands, p.text(n)) })
			if len(r.Commands) == 0 {
				p.errorf(n.Line, "commands must not be empty")
				r.Commands = []Text{{Line: n.Line}} // reported once, not again as missing
			}
		},
		"with":    func(n *yaml.Node) { r.With = p.values(n) },
		"env":     func(n *yaml.Node) { r.Env = p.values(n) },
		"timeout": func(n *yaml.Node) { r.Timeout = p.duration(n) },
	})
	return r
}

func (p *parser) branches(n *yaml.Node) []Branch {
	out := []Branch{} // never nil: marks the stage as parallel
	p.entries(n, func(key, value *yaml.Node) {
		p.fieldName(key)
		b := Branch{Name: key.Value, Line: key.Line}
		a := &AgentStep{}
		hs := p.agentHandlers(a)
		hs["run"] = func(n *yaml.Node) { b.Run = p.run(n) }
		seen := p.fields(value, hs)
		if seen == nil {
			return
		}
		switch {
		case (seen["agent"] == nil) == (seen["run"] == nil), seen["run"] != nil && len(seen) > 1:
			p.errorf(key.Line, "a parallel branch has either agent or run")
		case seen["agent"] != nil:
			b.Agent = a
			p.agentShape(a, seen)
		}
		out = append(out, b)
	})
	return out
}

func (p *parser) edgeHandlers(e *Edge) handlers {
	return handlers{
		"if":          func(n *yaml.Node) { e.If = p.text(n) },
		"to":          func(n *yaml.Node) { e.To = p.text(n) },
		"with":        func(n *yaml.Node) { e.With = p.values(n) },
		"maxAttempts": func(n *yaml.Node) { e.MaxAttempts = p.count(n) },
		"onExhausted": func(n *yaml.Node) { e.OnExhausted = p.text(n) },
	}
}

func (p *parser) edge(n *yaml.Node) Edge {
	e := Edge{Line: n.Line}
	hs := p.edgeHandlers(&e)
	hs["else"] = func(n *yaml.Node) { e.Else = true; e.To = p.text(n) }
	seen := p.fields(n, hs)
	if seen == nil {
		return e
	}
	conditional := seen["if"] != nil && seen["to"] != nil && seen["else"] == nil
	fallback := seen["else"] != nil && seen["if"] == nil && seen["to"] == nil
	if !conditional && !fallback {
		p.errorf(n.Line, "an entry of next has either if and to, or else")
	}
	return e
}

func (p *parser) waitEdge(n *yaml.Node) WaitEdge {
	e := WaitEdge{Edge: Edge{Line: n.Line}}
	hs := p.edgeHandlers(&e.Edge)
	hs["event"] = func(n *yaml.Node) { e.Event = p.text(n) }
	hs["allow"] = func(n *yaml.Node) { e.Allow = p.allow(n) }
	seen := p.fields(n, hs)
	if seen == nil {
		return e
	}
	for _, f := range []string{"event", "to"} {
		if seen[f] == nil {
			p.errorf(n.Line, "%s is required", f)
		}
	}
	return e
}
