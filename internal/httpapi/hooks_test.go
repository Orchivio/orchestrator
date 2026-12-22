package httpapi_test

import (
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/admin"
)

// connected connects tenant to adapter (external id ext) and returns the connection id.
func (e *connEnv) connected(tenant, adapter, ext string) string {
	e.t.Helper()
	if rec := e.connect(tenant, adapter, ext); rec.Code != 200 {
		e.t.Fatal(rec.Code, rec.Body.String())
	}
	c, err := e.store.ConnectionByExternalID(e.t.Context(), adapter, ext)
	if err != nil {
		e.t.Fatal(err)
	}
	return c.ID.String()
}

// enable turns on the webhook of a connection and returns its URL and secret.
func (e *connEnv) enable(tenant, id string) (string, string) {
	e.t.Helper()
	rec := e.do("POST", "/api/v1/tenants/"+tenant+"/connections/"+id+"/webhook", "")
	if rec.Code != 200 {
		e.t.Fatal(rec.Code, rec.Body.String())
	}
	m := decode(e.t, rec)
	return m["url"].(string), m["secret"].(string)
}

// hook posts a webhook delivery without any API token; hdr are name/value pairs.
func (e *connEnv) hook(path, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *connEnv) lastReceived(id string) bool {
	c, err := e.store.ConnectionByID(e.t.Context(), uuid.MustParse(id))
	return err == nil && c.WebhookLastReceivedAt != nil
}

func TestWebhookValidSignatureRoutesEvents(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	url, secret := e.enable("acme", id)
	e.conn.hookTracker = []*pluginv1.TrackerEvent{{ExternalId: "ev1"}}

	rec := e.hook("/hooks/linear/"+id+"?token=qt", `{"action":"create"}`,
		"X-Signature", secret, "Authorization", "Bearer orv_admin", "Content-Type", "application/json")

	if rec.Code != 204 || rec.Body.Len() != 0 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if url != "http://localhost:8088/hooks/linear/"+id {
		t.Fatalf("url = %q", url)
	}
	if got := e.routedEvents(); !slices.Equal(got, []string{"tracker:acme/ev1"}) {
		t.Fatalf("routed = %v", got)
	}
	calls := e.conn.webhookCalls()
	if len(calls) != 1 {
		t.Fatalf("calls = %+v", calls)
	}
	c := calls[0]
	if c.adapter != "linear" || c.kind != admin.KindTracker || c.cred != "plain-secret-ws1" || c.secret != secret ||
		c.token != "qt" || c.body != `{"action":"create"}` || c.headers["x-signature"] != secret || c.headers["content-type"] != "application/json" {
		t.Fatalf("call = %+v", c)
	}
	if _, ok := c.headers["authorization"]; ok {
		t.Fatal("authorization header forwarded")
	}
	if !e.lastReceived(id) {
		t.Fatal("last receipt not recorded")
	}
}

func TestWebhookPassesTenantCredentialsOfKind(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "github", "g1")
	e.connected("acme", "github", "g2")
	e.connected("acme", "linear", "ws1")
	e.connected("beta", "github", "g3")
	_, secret := e.enable("acme", id)

	if rec := e.hook("/hooks/github/"+id, `{}`, "X-Signature", secret); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}

	calls := e.conn.webhookCalls()
	if len(calls) != 1 || calls[0].cred != "plain-secret-g1" {
		t.Fatalf("calls = %+v", calls)
	}
	got := slices.Sorted(slices.Values(calls[0].creds))
	if !slices.Equal(got, []string{"plain-secret-g1", "plain-secret-g2"}) {
		t.Fatalf("creds = %v; want both acme code-host credentials", got)
	}
}

func TestWebhookInvalidSignatureIs401(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	e.enable("acme", id)
	e.conn.hookTracker = []*pluginv1.TrackerEvent{{ExternalId: "ev1"}}

	rec := e.hook("/hooks/linear/"+id, `{}`, "X-Signature", "forged")

	if rec.Code != 401 || rec.Body.Len() != 0 || len(e.routedEvents()) != 0 || e.lastReceived(id) {
		t.Fatal(rec.Code, rec.Body.String(), e.routedEvents())
	}
}

func TestWebhookWithOtherConnectionsSignatureIs401(t *testing.T) {
	e := newConnEnv(t)
	idA, idB := e.connected("acme", "linear", "ws1"), e.connected("beta", "linear", "ws2")
	_, secretA := e.enable("acme", idA)
	_, secretB := e.enable("beta", idB)
	e.conn.hookTracker = []*pluginv1.TrackerEvent{{ExternalId: "ev1"}}

	if rec := e.hook("/hooks/linear/"+idA, `{}`, "X-Signature", secretB); rec.Code != 401 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := e.hook("/hooks/linear/"+idA, `{}`, "X-Signature", secretA); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if got := e.routedEvents(); !slices.Equal(got, []string{"tracker:acme/ev1"}) {
		t.Fatalf("routed = %v", got)
	}
}

func TestWebhookUnknownOrInactiveConnectionIs404(t *testing.T) {
	e := newConnEnv(t)
	active := e.connected("acme", "linear", "ws1")
	_, secret := e.enable("acme", active)
	noHook := e.connected("acme", "github", "inst1")
	inactive := e.connected("beta", "linear", "ws2")
	e.enable("beta", inactive)
	e.store.conns[uuid.MustParse(inactive)].c.Status = admin.StatusNeedsReauth
	deleted := e.connected("beta", "github", "inst2")
	e.enable("beta", deleted)
	if rec := e.do("DELETE", "/api/v1/tenants/beta/connections/"+deleted, ""); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}

	for name, path := range map[string]string{
		"unknown id":    "/hooks/linear/" + uuid.NewString(),
		"malformed id":  "/hooks/linear/nope",
		"nil id":        "/hooks/linear/" + uuid.Nil.String(),
		"other adapter": "/hooks/github/" + active,
		"no webhook":    "/hooks/github/" + noHook,
		"inactive":      "/hooks/linear/" + inactive,
		"deleted":       "/hooks/github/" + deleted,
	} {
		if rec := e.hook(path, `{}`, "X-Signature", secret); rec.Code != 404 || rec.Body.Len() != 0 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if calls := e.conn.webhookCalls(); len(calls) != 0 {
		t.Fatalf("adapter called: %+v", calls)
	}
}

func TestWebhookBodyTooLargeIs413(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	_, secret := e.enable("acme", id)

	if rec := e.hook("/hooks/linear/"+id, strings.Repeat("x", 1<<20+1), "X-Signature", secret); rec.Code != 413 || rec.Body.Len() != 0 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if calls := e.conn.webhookCalls(); len(calls) != 0 {
		t.Fatalf("adapter called: %d", len(calls))
	}
	if rec := e.hook("/hooks/linear/"+id, strings.Repeat("x", 1<<20), "X-Signature", secret); rec.Code != 204 {
		t.Fatal("exactly 1 MiB:", rec.Code)
	}
}

func TestAppWideWebhookResolvesConnectionByExternalID(t *testing.T) {
	e := newConnEnv(t)
	e.connected("acme", "github", "inst1")
	e.connected("beta", "github", "inst2")
	e.conn.hookCodeHost = []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}
	e.conn.hookExternalID = "inst2"

	if rec := e.hook("/hooks/github", `{"installation":{"id":2}}`, "Authorization", "Bearer x"); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	e.conn.hookExternalID = "inst-unknown"
	if rec := e.hook("/hooks/github", `{}`); rec.Code != 204 {
		t.Fatal("unknown installation:", rec.Code, rec.Body.String())
	}

	if got := e.routedEvents(); !slices.Equal(got, []string{"codehost:beta/r1"}) {
		t.Fatalf("routed = %v", got)
	}
	calls := e.conn.webhookCalls()
	if len(calls) != 2 || calls[0].kind != admin.KindCodeHost || calls[0].cred != "" || calls[0].secret != "" || calls[0].headers["authorization"] != "Bearer x" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestWebhookResponseLeaksNoSecret(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	_, secret := e.enable("acme", id)
	e.conn.hookTracker = []*pluginv1.TrackerEvent{{ExternalId: "ev1"}}

	responses := []*httptest.ResponseRecorder{
		e.hook("/hooks/linear/"+id, `{}`, "X-Signature", secret),
		e.hook("/hooks/linear/"+id, `{}`, "X-Signature", secret+"x"),
		e.do("GET", "/api/v1/tenants/acme/connections/"+id, ""),
		e.do("GET", "/api/v1/tenants/acme/connections", ""),
	}

	for i, rec := range responses {
		if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Header().Get("Location"), secret) {
			t.Errorf("response %d leaks the secret: %s", i, rec.Body.String())
		}
	}
	if strings.Contains(e.logs.String(), secret) {
		t.Fatal("log leaks the secret")
	}
	if got := decode(t, responses[2])["webhook"]; got.(map[string]any)["configured"] != true || got.(map[string]any)["lastReceivedAt"] == nil {
		t.Fatalf("webhook = %v", got)
	}
	if rec := e.do("DELETE", "/api/v1/tenants/acme/connections/"+id+"/webhook", ""); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if got := decode(t, e.do("GET", "/api/v1/tenants/acme/connections/"+id, ""))["webhook"]; got.(map[string]any)["configured"] != false {
		t.Fatalf("after delete webhook = %v", got)
	}
	if rec := e.hook("/hooks/linear/"+id, `{}`, "X-Signature", secret); rec.Code != 404 {
		t.Fatal("after delete:", rec.Code)
	}
}

func TestWebhookRefusalsLogAtDebug(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	e.enable("acme", id)

	if rec := e.hook("/hooks/linear/"+id, `{}`, "X-Signature", "forged"); rec.Code != 401 {
		t.Fatal(rec.Code)
	}
	if rec := e.hook("/hooks/linear/"+uuid.NewString(), `{}`); rec.Code != 404 {
		t.Fatal(rec.Code)
	}

	if logs := e.logs.String(); strings.Count(logs, "level=DEBUG msg=\"webhook refused\"") != 2 || strings.Contains(logs, "level=WARN msg=\"webhook refused\"") {
		t.Fatalf("logs = %s", logs)
	}
}

func TestEnableWebhookWithoutCapabilityIs422(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	e.conn.noWebhooks = true

	rec := e.do("POST", "/api/v1/tenants/acme/connections/"+id+"/webhook", "")

	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `"webhook"`) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if e.store.conns[uuid.MustParse(id)].webhook != nil {
		t.Fatal("secret stored for an adapter without webhooks")
	}
}

func TestWebhookForOtherExternalIDRoutesNothing(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "github", "inst1")
	_, secret := e.enable("acme", id)
	e.conn.hookCodeHost = []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}
	e.conn.hookExternalID = "inst2"

	if rec := e.hook("/hooks/github/"+id, `{}`, "X-Signature", secret); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}

	if got := e.routedEvents(); len(got) != 0 || e.lastReceived(id) {
		t.Fatalf("routed = %v", got)
	}
	e.conn.hookExternalID = "inst1"
	if rec := e.hook("/hooks/github/"+id, `{}`, "X-Signature", secret); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if got := e.routedEvents(); !slices.Equal(got, []string{"codehost:acme/r1"}) {
		t.Fatalf("own external id: routed = %v", got)
	}
}

func TestWebhookSkipsBrokenSiblingCredential(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "github", "g1")
	broken := e.connected("acme", "github", "g2")
	_, secret := e.enable("acme", id)
	e.store.conns[uuid.MustParse(broken)].cred.Data = []byte("not sealed")
	e.conn.hookCodeHost = []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}

	if rec := e.hook("/hooks/github/"+id, `{}`, "X-Signature", secret); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}

	calls := e.conn.webhookCalls()
	if len(calls) != 1 || !slices.Equal(calls[0].creds, []string{"plain-secret-g1"}) {
		t.Fatalf("calls = %+v", calls)
	}
	if got := e.routedEvents(); !slices.Equal(got, []string{"codehost:acme/r1"}) {
		t.Fatalf("routed = %v", got)
	}
	if !strings.Contains(e.logs.String(), "connection credential unusable") || !strings.Contains(e.logs.String(), broken) {
		t.Fatalf("broken credential not logged: %s", e.logs.String())
	}
}

func TestWebhookOfUnassignedAdapterIs404(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	_, secret := e.enable("acme", id)
	tn := e.store.tenants["acme"]
	tn.TrackerAdapter = "other"
	e.store.tenants["acme"] = tn

	if rec := e.hook("/hooks/linear/"+id, `{}`, "X-Signature", secret); rec.Code != 404 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if calls := e.conn.webhookCalls(); len(calls) != 0 {
		t.Fatalf("adapter called: %+v", calls)
	}
}

func TestAppWideWebhookForInactiveConnectionRoutesNothing(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "github", "inst1")
	e.store.conns[uuid.MustParse(id)].c.Status = admin.StatusNeedsReauth
	e.conn.hookCodeHost = []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}
	e.conn.hookExternalID = "inst1"

	if rec := e.hook("/hooks/github", `{}`); rec.Code != 204 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if got := e.routedEvents(); len(got) != 0 || e.lastReceived(id) {
		t.Fatalf("routed = %v", got)
	}
}

func TestAppWideWebhookInvalidSignatureIs401(t *testing.T) {
	e := newConnEnv(t)
	e.connected("acme", "github", "inst1")
	e.conn.hookCodeHost = []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}
	e.conn.hookExternalID = "inst1"
	e.conn.hookErr = fmt.Errorf("handle webhook at github: %w", admin.ErrCredentialRejected)

	if rec := e.hook("/hooks/github", `{}`); rec.Code != 401 || rec.Body.Len() != 0 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if got := e.routedEvents(); len(got) != 0 {
		t.Fatalf("routed = %v", got)
	}
}

func TestHooksAuthorizationHeader(t *testing.T) {
	e := newConnEnv(t)
	tn := e.store.tenants["acme"]
	tn.TrackerAdapter = "jira-cloud"
	e.store.tenants["acme"] = tn
	id := e.connected("acme", "jira-cloud", "site-1")
	_, secret := e.enable("acme", id)
	e.conn.hookExternalID = "site-1"

	for path, wantAuthorization := range map[string]string{"/hooks/jira-cloud": "JWT abc", "/hooks/jira-cloud/" + id: ""} {
		e.conn.hookCalls = nil
		rec := e.hook(path, `{}`, "Authorization", "JWT abc", "Proxy-Authorization", "Basic cHJveHk=", "X-Signature", secret)
		if rec.Code != 204 {
			t.Fatal(path, rec.Code, rec.Body.String())
		}
		calls := e.conn.webhookCalls()
		if len(calls) == 0 {
			t.Fatalf("%s: adapter not called", path)
		}
		if got, ok := calls[0].headers["authorization"]; got != wantAuthorization || ok != (wantAuthorization != "") {
			t.Errorf("%s: authorization = %q", path, got)
		}
		if _, ok := calls[0].headers["proxy-authorization"]; ok {
			t.Errorf("%s: proxy-authorization forwarded", path)
		}
	}
	if strings.Contains(e.logs.String(), "JWT abc") {
		t.Fatal("authorization header logged")
	}
}

func TestEnableWebhookBody(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "linear", "ws1")
	path := "/api/v1/tenants/acme/connections/" + id + "/webhook"

	supplied := e.do("POST", path, `{"secret":" own-secret\n"}`)
	if supplied.Code != 200 || strings.Contains(supplied.Body.String(), "own-secret") {
		t.Fatal(supplied.Code, supplied.Body.String())
	}
	if m := decode(t, supplied); m["url"] != "http://localhost:8088/hooks/linear/"+id || len(m) != 1 {
		t.Fatalf("response = %v", m)
	}
	e.conn.hookTracker = []*pluginv1.TrackerEvent{{ExternalId: "ev1"}}
	if rec := e.hook("/hooks/linear/"+id, `{}`, "X-Signature", "own-secret"); rec.Code != 204 {
		t.Fatal("supplied secret not used:", rec.Code)
	}

	for _, body := range []string{"", "{}"} {
		rec := e.do("POST", path, body)
		if m := decode(t, rec); rec.Code != 200 || m["secret"] == nil || m["secret"] == "" {
			t.Fatalf("body %q: %d %v", body, rec.Code, m)
		}
	}

	for body, want := range map[string]int{`{"secret":"a\u0000b"}`: 422, `{"secret":1}`: 400, `{"other":"x"}`: 400} {
		if rec := e.do("POST", path, body); rec.Code != want || strings.Contains(rec.Body.String(), "a\\u0000b") {
			t.Errorf("body %s: %d %s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestWebhookUnsupportedWayIs404(t *testing.T) {
	e := newConnEnv(t)
	id := e.connected("acme", "github", "inst1")
	_, secret := e.enable("acme", id)
	e.conn.hookExternalID = "inst1"
	e.conn.noWebhooks, e.conn.noAppWebhooks = true, true

	for _, path := range []string{"/hooks/github/" + id, "/hooks/github"} {
		if rec := e.hook(path, `{}`, "X-Signature", secret); rec.Code != 404 || rec.Body.Len() != 0 {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if calls := e.conn.webhookCalls(); len(calls) != 0 {
		t.Fatalf("adapter called: %+v", calls)
	}
}
