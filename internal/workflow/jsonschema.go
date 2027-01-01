package workflow

import _ "embed"

var (
	//go:embed schema/agent.schema.json
	agentSchema []byte
	//go:embed schema/workflow.schema.json
	workflowSchema []byte
)

// JSONSchema returns the schema of "agent" or "workflow" files for editors,
// nil for other names. It covers one file; Check knows how files, stages and
// expressions fit together.
func JSONSchema(name string) []byte {
	switch name {
	case "agent":
		return agentSchema
	case "workflow":
		return workflowSchema
	}
	return nil
}
