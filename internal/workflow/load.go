package workflow

import (
	"errors"
	"io/fs"
	"path"
	"regexp"
)

const (
	workflowsDir = "workflows"
	agentsDir    = "agents"
)

var fileNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Load reads workflows/*.yaml and agents/*.md below fsys. Other files are
// ignored.
func Load(fsys fs.FS) (*Set, []Problem) {
	s := &Set{Workflows: map[string]*Workflow{}, Agents: map[string]*Agent{}}
	var ps []Problem
	found := false
	ps = append(ps, readDir(fsys, workflowsDir, ".yaml", func(file string, data []byte) []Problem {
		found = true
		w, ps := ParseWorkflow(file, data)
		if w != nil {
			s.Workflows[w.Name] = w
		}
		return ps
	})...)
	ps = append(ps, readDir(fsys, agentsDir, ".md", func(file string, data []byte) []Problem {
		a, ps := ParseAgent(file, data)
		s.Agents[a.Name] = a
		return ps
	})...)
	if !found && !HasErrors(ps) {
		ps = append(ps, Problem{Message: "no workflows found in " + workflowsDir + "/"})
	}
	sortProblems(ps)
	return s, ps
}

func readDir(fsys fs.FS, dir, ext string, f func(file string, data []byte) []Problem) []Problem {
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
		case ext == ".yaml" && path.Ext(file) == ".yml":
			ps = append(ps, Problem{File: file, Message: "use the .yaml extension"})
			continue
		case path.Ext(file) != ext:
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
