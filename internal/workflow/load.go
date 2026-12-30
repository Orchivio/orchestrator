package workflow

import (
	"bytes"
	"errors"
	"io/fs"
	"path"
	"regexp"
)

const (
	workflowsDir = "workflows"
	agentsDir    = "agents"
	skillsDir    = "skills"
	skillFile    = "SKILL.md"
)

var fileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Load reads workflows/*.yaml, agents/*.yaml and the names in skills/ below
// fsys. Other files are ignored.
func Load(fsys fs.FS) (*Set, []Problem) {
	s := &Set{Workflows: map[string]*Workflow{}, Agents: map[string]*Agent{}, Skills: map[string]bool{}, broken: map[string]bool{}}
	var ps []Problem
	found := false
	ps = append(ps, readDir(fsys, workflowsDir, func(file string, data []byte) []Problem {
		found = true
		w, ps := ParseWorkflow(file, data)
		if w == nil { // keep the name, others may call it
			w = &Workflow{Name: baseName(file), File: file}
		}
		s.Workflows[w.Name] = w
		s.broken[w.Name] = HasErrors(ps)
		return ps
	})...)
	ps = append(ps, readDir(fsys, agentsDir, func(file string, data []byte) []Problem {
		a, ps := ParseAgent(file, data)
		s.Agents[a.Name] = a
		return ps
	})...)
	ps = append(ps, s.readSkills(fsys)...)
	s.inheritAccess()
	if !found && !HasErrors(ps) {
		ps = append(ps, Problem{Message: "no workflows found in " + workflowsDir + "/"})
	}
	s.partial = HasErrors(ps)
	sortProblems(ps)
	return s, ps
}

// LoadAndCheck loads the files and checks what could be loaded. The program is
// nil if there is any error.
func LoadAndCheck(fsys fs.FS) (*Set, *Program, []Problem) {
	s, ps := Load(fsys)
	p, more := Check(s)
	ps = append(ps, more...)
	sortProblems(ps)
	return s, p, ps
}

// readSkills only checks that the skills exist; their text is for the agent.
func (s *Set) readSkills(fsys fs.FS) []Problem {
	entries, err := fs.ReadDir(fsys, skillsDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []Problem{{File: skillsDir, Message: err.Error()}}
	}
	var ps []Problem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := path.Join(skillsDir, e.Name())
		s.Skills[e.Name()] = true
		if !fileNamePattern.MatchString(e.Name()) {
			ps = append(ps, Problem{File: dir, Message: "invalid skill name, use lower-case letters, digits and -"})
			continue
		}
		data, err := fs.ReadFile(fsys, path.Join(dir, skillFile))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			ps = append(ps, Problem{File: dir, Message: skillFile + " is missing"})
		case err != nil:
			ps = append(ps, Problem{File: path.Join(dir, skillFile), Message: err.Error()})
		case len(bytes.TrimSpace(data)) == 0:
			ps = append(ps, Problem{File: path.Join(dir, skillFile), Message: "file is empty"})
		}
	}
	return ps
}

// inheritAccess gives stages without access the one of their agent.
func (s *Set) inheritAccess() {
	inherit := func(step *AgentStep) {
		if step == nil || step.Access.Value != "" {
			return
		}
		if a := s.Agents[step.Agent.Value]; a != nil && !a.broken {
			step.Access = Text{Value: a.Access.Value, Line: step.Agent.Line}
		}
	}
	for _, w := range s.Workflows {
		for _, st := range w.Stages {
			inherit(st.Agent)
			for _, b := range st.Parallel {
				inherit(b.Agent)
			}
		}
	}
}

func readDir(fsys fs.FS, dir string, f func(file string, data []byte) []Problem) []Problem {
	entries, err := fs.ReadDir(fsys, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []Problem{{File: dir, Message: err.Error()}}
	}
	var ps []Problem
	for _, e := range entries {
		file := path.Join(dir, e.Name())
		switch {
		case e.IsDir():
			continue
		case path.Ext(file) == ".yml":
			ps = append(ps, Problem{File: file, Message: "use the .yaml extension"})
			continue
		case path.Ext(file) != ".yaml":
			continue
		case !fileNamePattern.MatchString(baseName(file)):
			ps = append(ps, Problem{File: file, Message: "invalid file name, use lower-case letters, digits and -"})
			continue
		}
		data, err := fs.ReadFile(fsys, file)
		if err != nil {
			ps = append(ps, Problem{File: file, Message: err.Error()})
			continue
		}
		ps = append(ps, f(file, data)...)
	}
	return ps
}
