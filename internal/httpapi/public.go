package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/orchivio/orchestrator/internal/workflow"
)

const schemaSuffix = ".schema.json"

// NewPublic serves what needs no token: the version, which the command line
// tool compares with its own, and the JSON Schemas for editors.
func NewPublic(version string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"version": version}) // the client is gone
	})
	mux.HandleFunc("GET /schemas/{file}", func(w http.ResponseWriter, r *http.Request) {
		name, ok := strings.CutSuffix(r.PathValue("file"), schemaSuffix)
		schema := workflow.JSONSchema(name)
		if !ok || schema == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/schema+json")
		_, _ = w.Write(schema) // the client is gone
	})
	return mux
}
