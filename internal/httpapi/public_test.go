package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/orchivio/orchestrator/internal/workflow"
)

func TestPublic(t *testing.T) {
	h := NewPublic("1.2.3")
	for _, c := range []struct {
		method, path string
		code         int
		contentType  string
		body         string
	}{
		{"GET", "/version", http.StatusOK, "application/json", "{\"version\":\"1.2.3\"}\n"},
		{"GET", "/schemas/agent.schema.json", http.StatusOK, "application/schema+json", string(workflow.JSONSchema("agent"))},
		{"GET", "/schemas/workflow.schema.json", http.StatusOK, "application/schema+json", string(workflow.JSONSchema("workflow"))},
		{"GET", "/schemas/nope.schema.json", http.StatusNotFound, "", ""},
		{"GET", "/schemas/agent", http.StatusNotFound, "", ""},
		{"POST", "/version", http.StatusMethodNotAllowed, "", ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != c.code {
			t.Errorf("%s %s: code %d, want %d", c.method, c.path, rec.Code, c.code)
		}
		if c.code == http.StatusOK && (rec.Body.String() != c.body || rec.Header().Get("Content-Type") != c.contentType) {
			t.Errorf("%s: %s %.80s", c.path, rec.Header().Get("Content-Type"), rec.Body)
		}
	}
}
