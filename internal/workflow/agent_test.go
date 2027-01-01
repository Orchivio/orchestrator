package workflow

import (
	"testing"
	"testing/fstest"
)

// checkWithAgents checks one workflow with the stages given, whose agents are
// given by name; apiVersion and instructions are added.
func checkWithAgents(t *testing.T, stages string, files map[string]string) []Problem {
	t.Helper()
	fsys := fstest.MapFS{"workflows/m.yaml": {Data: []byte("apiVersion: orchivio/v1\n" + assigned + "start: a\nstages:\n" + stages + "repos: [{ repo: acme/web }]\n")}}
	for name, body := range files {
		if name[0] != 's' { // not a skill
			body = "apiVersion: orchivio/v1\ninstructions: Do it.\n" + body
		}
		fsys[name] = &fstest.MapFile{Data: []byte(body)}
	}
	_, _, ps := LoadAndCheck(fsys)
	return ps
}

func TestAgentAccessIsTheLimit(t *testing.T) {
	const written = "[{ if: size(result.changedFiles) > 0, to: end }, { else: end }]"
	stage := func(access, next string) string {
		return "  a: { agent: dev, prompt: hi" + access + ", next: " + next + " }\n"
	}
	const end = "[{ else: end }]"
	for name, c := range map[string]struct {
		stages, agent string
		want          []string
	}{
		"stage needs more":       {stage(", access: write", end), "access: read\n", []string{"5: error: access: write is more than agents/dev.yaml allows (read)"}},
		"none allows no code":    {stage(", access: read", end), "access: none\n", []string{"5: error: access: read is more than agents/dev.yaml allows (none)"}},
		"stage needs less":       {stage(", access: read", end), "access: write\n", nil},
		"same":                   {stage(", access: read", end), "access: read\n", nil},
		"taken from the agent":   {stage("", written), "access: write\n", nil},
		"read has no changes":    {stage("", written), "access: read\n", []string{"5: error: undefined field 'changedFiles'"}},
		"no limit":               {stage(", access: write", written), "", nil},
		"set nowhere":            {stage("", written), "", []string{"5: error: access is required, neither this stage nor agents/dev.yaml sets it"}},
		"broken agent":           {stage("", written), "access: rw\n", []string{"3: error: access must be none, read or write"}},
		"branch needs more":      {"  a: { parallel: { x: { agent: dev, access: read, check: true }, y: { run: { commands: [ls] } } }, next: " + end + " }\n", "access: none\n", []string{"5: error: access: read is more than"}},
		"branch inherits write":  {"  a: { parallel: { x: { agent: dev, check: true }, y: { run: { commands: [ls] } } }, next: " + end + " }\n", "access: write\n", []string{`5: error: parallel branch "x" must not write`}},
		"all repos with inherit": {"  a: { agent: dev, prompt: hi, repos: all, next: " + end + " }\n", "access: read\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			wantProblems(t, checkWithAgents(t, c.stages, map[string]string{"agents/dev.yaml": c.agent}), c.want...)
		})
	}
}

func TestAgentSkills(t *testing.T) {
	const stage = "  a: { agent: dev, access: read, prompt: hi, next: [{ else: end }] }\n"
	const agent = "skills: [java-style, nope]\n"
	wantProblems(t, checkWithAgents(t, stage, map[string]string{"agents/dev.yaml": agent, "skills/java-style/SKILL.md": "Use records.\n", "skills/README.md": "x"}),
		`3: error: unknown skill "nope", expected skills/nope/SKILL.md`)
	wantProblems(t, checkWithAgents(t, stage, map[string]string{"agents/dev.yaml": agent, "skills/java-style/other.md": "x", "skills/nope/SKILL.md": " \n"}),
		"0: error: SKILL.md is missing", "0: error: file is empty")
	wantProblems(t, checkWithAgents(t, stage, map[string]string{"agents/dev.yaml": "", "skills/Java Style/SKILL.md": "x"}), "0: error: invalid skill name")
}
