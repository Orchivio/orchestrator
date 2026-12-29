package workflow

import "slices"

// link is one possible step from a stage to another stage.
type link struct {
	To      string
	Bounded bool // limited by maxAttempts
	Line    int
	Edge    *Edge // the edge it belongs to, also for onExhausted; nil for onTimeout
}

func isFixedTarget(name string) bool { return slices.Contains(reservedStages, name) }

// outEdges returns the edges of next or waitFor by reference.
func (st *Stage) outEdges() []*Edge {
	var out []*Edge
	for i := range st.Next {
		out = append(out, &st.Next[i])
	}
	if st.Wait != nil {
		for i := range st.Wait.On {
			out = append(out, &st.Wait.On[i].Edge)
		}
	}
	return out
}

// links returns the steps to existing stages; fixed and unknown targets are
// left out.
func (w *Workflow) links(name string) []link {
	st := w.Stages[name]
	var out []link
	add := func(l link) {
		if w.Stages[l.To] != nil {
			out = append(out, l)
		}
	}
	for _, e := range st.outEdges() {
		add(link{To: e.To.Value, Bounded: e.MaxAttempts > 0, Line: e.Line, Edge: e})
		add(link{To: e.OnExhausted.Value, Line: e.Line, Edge: e})
	}
	if st.Wait != nil {
		add(link{To: st.Wait.OnTimeout.Value, Line: st.Wait.OnTimeout.Line})
	}
	return out
}

// reach returns the stages reachable from start, start included, over the
// links that pass follow.
func (w *Workflow) reach(start string, follow func(from string, l link) bool) map[string]bool {
	seen := map[string]bool{}
	if w.Stages[start] == nil {
		return seen
	}
	todo := []string{start}
	seen[start] = true
	for len(todo) > 0 {
		from := todo[0]
		todo = todo[1:]
		for _, l := range w.links(from) {
			if !seen[l.To] && follow(from, l) {
				seen[l.To] = true
				todo = append(todo, l.To)
			}
		}
	}
	return seen
}

func anyLink(string, link) bool { return true }

// dominates reports whether every way from the start to b passes a first.
func (w *Workflow) dominates(a, b string) bool {
	if a == b || w.Start.Value == a {
		return a != b
	}
	return !w.reach(w.Start.Value, func(_ string, l link) bool { return l.To != a })[b]
}

// runsBefore reports whether a can have finished when b starts.
func (w *Workflow) runsBefore(a, b string) bool {
	return slices.ContainsFunc(w.links(a), func(l link) bool { return w.reach(l.To, anyLink)[b] })
}

// unboundedCycles returns one path per cycle without maxAttempts, with the
// line of the step that closes it.
func (w *Workflow) unboundedCycles() (paths [][]string, lines []int) {
	const open, done = 1, 2
	state := map[string]int{}
	var path []string
	var walk func(string)
	walk = func(name string) {
		state[name] = open
		path = append(path, name)
		for _, l := range w.links(name) {
			if l.Bounded {
				continue
			}
			switch state[l.To] {
			case open:
				cycle := slices.Clone(path[slices.Index(path, l.To):])
				paths = append(paths, append(cycle, l.To))
				lines = append(lines, l.Line)
			case 0:
				walk(l.To)
			}
		}
		path = path[:len(path)-1]
		state[name] = done
	}
	for _, name := range w.Order {
		if state[name] == 0 {
			walk(name)
		}
	}
	return paths, lines
}
