package workflow

// cronEvent is the event type of cron triggers; files use cron: instead.
const cronEvent = "cron"

// eventDef describes a trigger. HasTicket means the ticket is never null.
type eventDef struct {
	Fields    map[string]*Schema
	HasTicket bool
}

// actionDef describes an action; it needs a ticket if NeedsTicket.
type actionDef struct {
	With        map[string]*Schema
	Result      map[string]*Schema
	NeedsTicket bool
}

func kind(t string) *Schema { return &Schema{Type: t} }

func required(t string) *Schema { return &Schema{Type: t, Required: true} }

func texts() *Schema { return &Schema{Type: "array", Items: required("string")} }

func object(fields map[string]*Schema) *Schema {
	return &Schema{Type: typeObject, Fields: fields, Required: true}
}

var events = map[string]eventDef{
	"ticket.assigned": {HasTicket: true},
	"ticket.commented": {HasTicket: true, Fields: map[string]*Schema{
		"text": kind("string"), "mentionsBot": kind("boolean"), "command": kind("string")}},
	"ticket.status_changed": {HasTicket: true, Fields: map[string]*Schema{
		"from": kind("string"), "to": kind("string")}},
	"pr.commented": {Fields: map[string]*Schema{
		"text": kind("string"), "mentionsBot": kind("boolean"), "repo": kind("repo"), "branch": kind("string"),
		"prUrl": kind("string"), "byOrchivio": kind("boolean"),
		"file": kind("string"), "line": kind("integer"), "diffHunk": kind("string")}},
	"pr.approved": {Fields: map[string]*Schema{
		"repo": kind("repo"), "branch": kind("string"), "prUrl": kind("string"), "byOrchivio": kind("boolean"),
		"allApproved": kind("boolean")}},
	cronEvent: {Fields: map[string]*Schema{"scheduledAt": kind("string")}},
}

var actions = map[string]actionDef{
	"ticket.comment":    {With: map[string]*Schema{"text": required("string")}, NeedsTicket: true},
	"ticket.set_status": {With: map[string]*Schema{"status": required("string")}, NeedsTicket: true},
	"pr.open":           {Result: map[string]*Schema{"urls": texts()}},
	"pr.comment":        {With: map[string]*Schema{"text": required("string")}},
	"pr.merge": {With: map[string]*Schema{"onlyOrchivio": kind("boolean")}, Result: map[string]*Schema{
		"merged": required("boolean"), "reason": kind("string"), "urls": texts()}},
}

// builtinPrefixes are the action groups that do not belong to plugins.
var builtinPrefixes = []string{"ticket", "pr"}

var ticketSchema = &Schema{Type: typeObject, Fields: map[string]*Schema{
	"ref": kind("string"), "title": kind("string"), "description": kind("string"), "status": kind("string"),
	"labels": texts(), "components": texts(), "fields": kind(typeTexts), "url": kind("string"), "provider": kind("string"),
}}

// Names an expression can use; forEach entries must not hide them.
var scopeNames = []string{"event", "ticket", "inputs", "input", "result", "results", "stages"}
