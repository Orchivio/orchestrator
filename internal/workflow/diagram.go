package workflow

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// labelEscaper uses Mermaid entity codes.
var labelEscaper = strings.NewReplacer("#", "#35;", `"`, "#quot;", "|", "#124;", "<", "#lt;")

type diagram struct {
	nodes, edges strings.Builder
	targets      []string // fixed targets in use
}

// Diagram draws the workflow as a Mermaid flowchart.
func Diagram(w *Workflow) string {
	d := &diagram{}
	for i, t := range w.Triggers {
		d.node("  ", fmt.Sprint("t", i), `(["`, `"])`, triggerLabel(t)...)
	}
	for _, name := range w.Order {
		d.stage(w.Stages[name])
	}
	for i := range w.Triggers {
		d.edge(fmt.Sprint("t", i), "-->", "", d.id(w.Start.Value))
	}
	for _, name := range w.Order {
		d.links(w.Stages[name])
	}
	for _, t := range d.targets {
		d.node("  ", "t_"+t, `((("`, `")))`, t)
	}
	return "flowchart TD\n" + d.nodes.String() + d.edges.String()
}

func triggerLabel(t Trigger) []string {
	if t.Cron.Value != "" {
		return []string{strings.TrimSpace("cron " + t.Cron.Value + " " + t.Timezone.Value)}
	}
	if t.If.Value == "" {
		return []string{t.Event.Value}
	}
	return []string{t.Event.Value, t.If.Value}
}

func (d *diagram) node(indent, id, open, end string, lines ...string) {
	for i := range lines {
		lines[i] = label(lines[i])
	}
	fmt.Fprintf(&d.nodes, "%s%s%s%s%s\n", indent, id, open, strings.Join(lines, "<br/>"), end)
}

func (d *diagram) edge(from, arrow, text, to string) {
	if text = label(text); text != "" {
		arrow += `|"` + text + `"|`
	}
	fmt.Fprintf(&d.edges, "  %s %s %s\n", from, arrow, to)
}

func label(s string) string {
	return labelEscaper.Replace(strings.Join(strings.Fields(s), " "))
}

// id is prefixed so that no stage name collides with a Mermaid keyword.
func (d *diagram) id(target string) string {
	if !isFixedTarget(target) {
		return "s_" + target
	}
	if !slices.Contains(d.targets, target) {
		d.targets = append(d.targets, target)
	}
	return "t_" + target
}

func (d *diagram) stage(st *Stage) {
	id := "s_" + st.Name
	switch {
	case st.Agent != nil, st.Run != nil:
		d.worker("  ", id, st.Name, st.Agent, st.Run)
	case st.Action != nil:
		d.node("  ", id, `[/"`, `"/]`, st.Name, st.Action.Name.Value)
	case st.Workflow != nil:
		lines := []string{st.Name, "workflow: " + st.Workflow.Name.Value}
		if f := st.Workflow.ForEach; f != nil {
			lines = append(lines, "for each: "+f.List.Value)
		}
		d.node("  ", id, `[["`, `"]]`, lines...)
	case st.Parallel != nil:
		fmt.Fprintf(&d.nodes, "  subgraph %s[\"%s\"]\n", id, label(st.Name))
		for i, b := range st.Parallel {
			// The number keeps branch b of stage a apart from a stage a_b.
			d.worker("    ", fmt.Sprintf("b%d_%s", i, st.Name), b.Name, b.Agent, b.Run)
		}
		d.nodes.WriteString("  end\n")
	case st.Wait != nil:
		d.node("  ", id, `{{"`, `"}}`, st.Name, "wait")
	default:
		d.node("  ", id, `{"`, `"}`, st.Name)
	}
}

func (d *diagram) worker(indent, id, name string, a *AgentStep, r *RunStep) {
	if a != nil {
		d.node(indent, id, `["`, `"]`, name, "agent: "+a.Agent.Value)
		return
	}
	what := r.Use.Value
	if what == "" {
		what = r.Commands[0].Value
	}
	d.node(indent, id, `[["`, `"]]`, name, "run: "+what)
}

func (d *diagram) links(st *Stage) {
	from := "s_" + st.Name
	for i, e := range st.outEdges() {
		text := e.If.Value
		if st.Wait != nil {
			text = strings.TrimSuffix(st.Wait.On[i].Event.Value+": "+text, ": ")
		}
		if e.MaxAttempts > 0 {
			text += fmt.Sprintf(" (max %d)", e.MaxAttempts)
		}
		d.edge(from, "-->", text, d.id(e.To.Value))
		if e.MaxAttempts > 0 {
			d.edge(from, "-.->", fmt.Sprintf("after %d attempts", e.MaxAttempts), d.id(e.OnExhausted.Value))
		}
	}
	if st.Wait != nil && st.Wait.Timeout > 0 {
		d.edge(from, "-.->", "after "+shortDuration(st.Wait.Timeout), d.id(st.Wait.OnTimeout.Value))
	}
}

func shortDuration(t time.Duration) string {
	const day = 24 * time.Hour
	if t%day == 0 {
		return fmt.Sprintf("%dd", t/day)
	}
	s := t.String() // like 1h0m0s
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
