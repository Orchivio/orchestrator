package workflow

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

const timeoutEvent = "timeout" // in a case: the time limit of waitFor passes

// Case holds the made-up values for a simulation: what starts the run and
// what each stage returns.
type Case struct {
	Event   *CaseEvent     // nil if Inputs starts the workflow directly
	Inputs  map[string]any // nil if Event is set
	Ticket  map[string]any // nil without a ticket
	Results map[string]CaseResult
	Events  map[string][]CaseEvent // for waiting stages
}

type CaseEvent struct {
	Type   string
	Groups []string
	Fields map[string]any
}

// CaseResult is one result for every visit, or a list with one per visit.
type CaseResult struct {
	Every    any
	PerVisit []any // nil if Every counts
}

// ParseCase reads a case file.
func ParseCase(file string, data []byte) (*Case, []Problem) {
	p := &parser{file: file}
	c := &Case{Results: map[string]CaseResult{}, Events: map[string][]CaseEvent{}}
	root := p.document(data)
	if root == nil {
		return nil, p.problems
	}
	var groups []string
	seen := p.fields(root, handlers{
		"event":   func(n *yaml.Node) { e := p.caseEvent(n, false); c.Event = &e },
		"groups":  func(n *yaml.Node) { groups = p.names(n) },
		"ticket":  func(n *yaml.Node) { c.Ticket = p.normalized(n, ticketSchema) },
		"inputs":  func(n *yaml.Node) { c.Inputs = p.mapping(n) },
		"results": func(n *yaml.Node) { p.entries(n, func(k, v *yaml.Node) { c.Results[k.Value] = p.caseResult(v) }) },
		"events": func(n *yaml.Node) {
			p.entries(n, func(k, v *yaml.Node) {
				p.each(v, func(n *yaml.Node) { c.Events[k.Value] = append(c.Events[k.Value], p.caseEvent(n, true)) })
			})
		},
	})
	if seen != nil && (seen["event"] == nil) == (seen["inputs"] == nil) {
		p.errorf(root.Line, "a case has either event or inputs")
	}
	if c.Event != nil {
		c.Event.Groups = append(c.Event.Groups, groups...)
	}
	sortProblems(p.problems)
	return c, p.problems
}

func (p *parser) names(n *yaml.Node) []string {
	var out []string
	p.each(n, func(n *yaml.Node) { out = append(out, p.text(n).Value) })
	return out
}

func (p *parser) mapping(n *yaml.Node) map[string]any {
	if n.Kind != yaml.MappingNode {
		p.errorf(n.Line, "must be a mapping")
		return map[string]any{}
	}
	m, ok := p.literal(n).(map[string]any)
	if !ok && len(n.Content) > 0 {
		p.errorf(n.Line, "field names must be plain text, quote numbers")
	}
	return orEmpty(m)
}

func (p *parser) normalized(n *yaml.Node, s *Schema) map[string]any {
	v, err := s.Normalize(p.mapping(n))
	if err != nil {
		p.errorf(n.Line, "%v", err)
		return map[string]any{}
	}
	return v.(map[string]any)
}

func (p *parser) caseEvent(n *yaml.Node, waiting bool) CaseEvent {
	fields := p.mapping(n)
	e := CaseEvent{Fields: map[string]any{}}
	e.Type, _ = fields["type"].(string)
	delete(fields, "type")
	if groups, ok := fields["groups"].([]any); ok {
		for _, g := range groups {
			e.Groups = append(e.Groups, fmt.Sprint(g))
		}
		delete(fields, "groups")
	}
	def, known := events[e.Type]
	if waiting && e.Type == timeoutEvent {
		known = true
	}
	if !known {
		p.errorf(n.Line, "unknown event %q, known: %s", e.Type, strings.Join(sortedKeys(events), ", "))
		return e
	}
	v, err := object(def.Fields).Normalize(fields)
	if err != nil {
		p.errorf(n.Line, "%v", err)
		return e
	}
	e.Fields = v.(map[string]any)
	return e
}

func (p *parser) caseResult(n *yaml.Node) CaseResult {
	v := p.literal(n)
	if list, ok := v.([]any); ok {
		return CaseResult{PerVisit: list}
	}
	return CaseResult{Every: v}
}
