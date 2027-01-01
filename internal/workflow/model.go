// Package workflow loads, checks, draws and simulates the workflow files of a
// project. It runs nothing and knows no server, database or network.
package workflow

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// APIVersion is the only supported file format version.
const APIVersion = "orchivio/v1"

// Fixed targets of an edge; no stage may use these names.
const (
	TargetEnd  = "end"
	TargetFail = "fail"
	TargetAsk  = "ask"
)

// Values of AgentStep.Access.
const (
	AccessNone  = "none"
	AccessRead  = "read"
	AccessWrite = "write"
)

// ReposAll as AgentStep.Repos gives a reading agent every permitted repo.
const ReposAll = "all"

// Severity tells whether a problem makes the files unusable.
type Severity int

const (
	Error Severity = iota
	Warning
)

func (s Severity) String() string {
	if s == Warning {
		return "warning"
	}
	return "error"
}

// Problem is one finding in a file; Line 0 and File "" mean "no position".
type Problem struct {
	File     string
	Line     int
	Severity Severity
	Message  string
}

func (p Problem) String() string {
	pos := ""
	if p.File != "" {
		pos = p.File + ":"
		if p.Line > 0 {
			pos += fmt.Sprintf("%d:", p.Line)
		}
		pos += " "
	}
	return fmt.Sprintf("%s%s: %s", pos, p.Severity, p.Message)
}

// HasErrors reports whether at least one problem is an error.
func HasErrors(ps []Problem) bool {
	return slices.ContainsFunc(ps, func(p Problem) bool { return p.Severity == Error })
}

func sortProblems(ps []Problem) {
	slices.SortStableFunc(ps, func(a, b Problem) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Message, b.Message)
	})
}

// Text is a scalar with the line its content starts on.
type Text struct {
	Value string
	Line  int
}

// Set holds all files of one project, keyed by name.
type Set struct {
	Workflows map[string]*Workflow
	Agents    map[string]*Agent
	Skills    map[string]bool
	broken    map[string]bool // workflows with problems in the file itself
	partial   bool            // some file has errors, so references may be missing
}

// Agent says who works; the stage says on what.
type Agent struct {
	Name, File, Description, Model, Instructions string

	Access Text // the most a stage may ask for, empty for no limit
	Skills []Text
	MCP    map[string]MCPServer // by the name the project gives the server
	broken bool                 // the file has problems
}

// MCPServer limits what an agent may use of a server.
type MCPServer struct {
	Tools    []string
	AllTools bool
}

type Workflow struct {
	Name, File string
	Triggers   []Trigger
	Inputs     map[string]*Schema
	Repos      []RepoRule
	Start      Text
	Stages     map[string]*Stage
	Order      []string // stage names in file order
}

// Trigger starts a workflow by event or by cron.
type Trigger struct {
	Event, If, Cron, Timezone Text
	Allow                     *Allow
	Line                      int
}

// Allow names the groups whose members may trigger; Anyone lifts the limit.
type Allow struct {
	Anyone bool
	Groups []string
}

// RepoRule selects Repo when If holds, or names the fallback in Else.
type RepoRule struct {
	Repo, If, Else Text
	Line           int
}

// Stage has at most one activity; without one it only branches.
type Stage struct {
	Name     string
	Line     int
	Agent    *AgentStep
	Run      *RunStep
	Action   *ActionStep
	Workflow *WorkflowStep
	Parallel []Branch
	Wait     *WaitStep
	Next     []Edge
}

type AgentStep struct {
	Agent, Access, Prompt, Repos Text
	Result                       map[string]*Schema
	Check                        bool
}

type RunStep struct {
	Image, Use, Repo Text
	Commands         []Text
	With, Env        map[string]Value
	Timeout          time.Duration // 0 = default
	Line             int
}

type ActionStep struct {
	Name Text
	With map[string]Value
}

type WorkflowStep struct {
	Name    Text
	With    map[string]Value
	Repos   Text
	ForEach *ForEach
}

// ForEach runs the workflow once per list entry. MaxItems 0 means missing.
type ForEach struct {
	List, As, Key         Text
	MaxItems, MaxParallel int
}

// Branch is one side of a parallel stage: an agent or a container.
type Branch struct {
	Name  string
	Agent *AgentStep
	Run   *RunStep
	Line  int
}

type WaitStep struct {
	On        []WaitEdge
	Timeout   time.Duration // 0 = wait forever
	OnTimeout Text
}

type WaitEdge struct {
	Event Text
	Allow *Allow
	Edge
}

// Edge leads to a stage or a fixed target. MaxAttempts 0 means unlimited.
type Edge struct {
	If, To      Text
	Else        bool
	With        map[string]Value
	MaxAttempts int
	OnExhausted Text
	Line        int
}

// Value is an entry of with or env: strings are templates (Text), everything
// else is taken as it is (Literal).
type Value struct {
	Text    *Text
	Literal any
	Line    int
}

// Schema describes an input or a result field.
type Schema struct {
	Type     string // string, integer, number, boolean, array, repo, object
	Enum     []string
	Items    *Schema            // of an array
	Fields   map[string]*Schema // of an object
	Default  any
	Required bool
	Line     int
}
