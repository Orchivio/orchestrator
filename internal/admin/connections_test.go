package admin_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/orchivio/orchestrator/internal/admin"
	"github.com/orchivio/orchestrator/internal/config"
	"github.com/orchivio/orchestrator/internal/secretbox"
)

const testKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" // 32 bytes 0..31

// fakeConnector plays the adapters; completed is what CompleteConnect returns.
type fakeConnector struct {
	mu                    sync.Mutex
	state, redirect, kind string
	completed             admin.Completed
	completeErr           error
	completeCalls         int
	disconnected          [][]byte
	refreshed             admin.Completed
	refreshErr            error
	refreshedWith         [][]byte
	onRefresh             func()          // runs before Refresh answers, without the lock
	block                 bool            // Refresh and CheckAccess wait for ctx to end
	denied                map[string]bool // items CheckAccess denies
	checkErr              error
	checks                []checkCall
	form                  []admin.FormField
	formErr               error
	formCalls             int
	noWebhooks            bool                // WebhookSupport.Connection is false
	noAppWebhooks         bool                // WebhookSupport.App is false
	webhookURL            string              // last webhook URL from CompleteConnect or Refresh
	hookStep1, hookStep2  admin.WebhookResult // HandleWebhook answers without / with a credential
	hookCalls             []hookCall
}

type hookCall struct {
	cred, secret string
	creds        []string
}

type checkCall struct {
	adapter, kind string
	creds         []string
	items         []string
}

func (f *fakeConnector) BeginConnect(_ context.Context, adapter, kind, tenant, redirectURI, state string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state, f.redirect, f.kind = state, redirectURI, kind
	return "https://provider.example/authorize?state=" + state, nil
}

func (f *fakeConnector) CompleteConnect(_ context.Context, adapter, kind, redirectURI, webhookURL string, query map[string]string) (admin.Completed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls++
	f.redirect, f.kind, f.webhookURL = redirectURI, kind, webhookURL
	return f.completed, f.completeErr
}

func (f *fakeConnector) Form(context.Context, string, string) ([]admin.FormField, error) {
	return f.form, nil
}

func (f *fakeConnector) CompleteForm(context.Context, string, string, map[string]string) (admin.Completed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.formCalls++
	return f.completed, f.formErr
}

func (f *fakeConnector) Refresh(ctx context.Context, _, _ string, data []byte, _ *time.Time, webhookURL string) (admin.Completed, error) {
	if f.onRefresh != nil {
		f.onRefresh()
	}
	if f.block {
		<-ctx.Done()
		return admin.Completed{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshedWith = append(f.refreshedWith, data)
	f.webhookURL = webhookURL
	return f.refreshed, f.refreshErr
}

func (f *fakeConnector) Disconnect(_ context.Context, adapter, kind string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnected = append(f.disconnected, data)
	return errors.New("provider down") // best effort: must not block the delete
}

func (f *fakeConnector) CheckAccess(ctx context.Context, adapter, kind string, creds [][]byte, items []string) ([]string, error) {
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	call := checkCall{adapter: adapter, kind: kind, items: items}
	for _, c := range creds {
		call.creds = append(call.creds, string(c))
	}
	f.checks = append(f.checks, call)
	var denied []string
	for _, it := range items {
		if f.denied[it] {
			denied = append(denied, it)
		}
	}
	return denied, f.checkErr
}

func (f *fakeConnector) WebhookSupport(context.Context, string, string) (admin.WebhookSupport, error) {
	return admin.WebhookSupport{Connection: !f.noWebhooks, App: !f.noAppWebhooks}, nil
}

func (f *fakeConnector) HandleWebhook(_ context.Context, _, _ string, cred []byte, creds [][]byte, secret string, _ map[string]string, _ []byte,
	_ string) (admin.WebhookResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := hookCall{cred: string(cred), secret: secret}
	for _, c := range creds {
		call.creds = append(call.creds, string(c))
	}
	f.hookCalls = append(f.hookCalls, call)
	if cred != nil {
		return f.hookStep2, nil
	}
	return f.hookStep1, nil
}

type connEnv struct {
	svc   *admin.Service
	store *memStore
	conn  *fakeConnector
	box   *secretbox.Box
	now   time.Time
	logs  *bytes.Buffer
}

func newConnEnv(t *testing.T) *connEnv {
	t.Helper()
	return newConnEnvAt(t, "http://localhost:8088")
}

// newConnEnvAt is newConnEnv with ORCHIVIO_PUBLIC_URL publicURL and a jira-cloud adapter.
func newConnEnvAt(t *testing.T, publicURL string) *connEnv {
	t.Helper()
	box, err := secretbox.New(testKey)
	if err != nil {
		t.Fatal(err)
	}
	e := &connEnv{store: newMemStore(), conn: &fakeConnector{}, box: box, now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), logs: &bytes.Buffer{}}
	adapters := map[string]string{"linear": "adapter-linear:7101", "github": "adapter-github:7201", "gitlab": "adapter-gitlab:7301",
		"jira-cloud": "adapter-jira:7401"}
	e.svc = admin.NewService(e.store, adapters, box, e.conn, publicURL, func() time.Time { return e.now }, uuid.New,
		slog.New(slog.NewTextHandler(e.logs, nil)))
	seed(t, e.svc)
	return e
}

// connect runs authorize + callback for adapter and returns the callback result.
func (e *connEnv) connect(t *testing.T, adapter, externalID string) (admin.Connection, error) {
	t.Helper()
	if _, err := e.svc.Authorize(ctx, "acme", adapter); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte("plain-" + externalID), Label: "Label " + externalID, ExternalID: externalID}
	return e.svc.Callback(ctx, adapter, map[string]string{"code": "c0de", "state": e.conn.state})
}

func TestAuthorizeStoresHashedStateAndReturnsAdapterURL(t *testing.T) {
	e := newConnEnv(t)
	url, err := e.svc.Authorize(ctx, "acme", "github")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://provider.example/authorize?state="+e.conn.state || e.conn.redirect != "http://localhost:8088/oauth/callback/github" ||
		e.conn.kind != admin.KindCodeHost || len(e.conn.state) < 40 {
		t.Fatalf("url=%q redirect=%q kind=%q state len %d", url, e.conn.redirect, e.conn.kind, len(e.conn.state))
	}
	sum := sha256.Sum256([]byte(e.conn.state))
	st, ok := e.store.states[string(sum[:])]
	if !ok || len(e.store.states) != 1 || st.adapter != "github" || st.kind != admin.KindCodeHost || !st.expires.Equal(e.now.Add(10*time.Minute)) {
		t.Fatalf("states = %+v", e.store.states)
	}
	if _, raw := e.store.states[e.conn.state]; raw {
		t.Fatal("state stored in plain")
	}
}

func TestAuthorizeRejectsAdapterNotAssignedToTenant(t *testing.T) {
	e := newConnEnv(t)
	_, err := e.svc.Authorize(ctx, "acme", "jira")
	var ve *admin.ValidationError
	if !errors.As(err, &ve) || !hasField(ve, "adapter") || len(e.store.states) != 0 {
		t.Fatalf("err = %v", err)
	}
	if _, err := e.svc.Authorize(ctx, "nope", "github"); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("unknown tenant: %v", err)
	}
}

func TestCallbackCreatesConnection(t *testing.T) {
	e := newConnEnv(t)
	refresh := e.now.Add(12 * time.Hour)
	if _, err := e.svc.Authorize(ctx, "acme", "linear"); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte("plain-token"), RefreshAfter: &refresh, Label: "Acme WS", ExternalID: "ws1"}
	c, err := e.svc.Callback(ctx, "linear", map[string]string{"code": "c0de", "state": e.conn.state})
	if err != nil {
		t.Fatal(err)
	}
	if c.Kind != admin.KindTracker || c.Label != "Acme WS" || c.ExternalID != "ws1" || c.Status != admin.StatusActive ||
		c.TenantSlug != "acme" || !c.RefreshAfter.Equal(refresh) || e.conn.redirect != "http://localhost:8088/oauth/callback/linear" {
		t.Fatalf("conn = %+v redirect %q", c, e.conn.redirect)
	}
	cred := e.store.conns[c.ID].cred
	plain, err := e.box.Open(cred.KeyID, cred.Data)
	if err != nil || string(plain) != "plain-token" || bytes.Contains(cred.Data, []byte("plain-token")) {
		t.Fatalf("cred %+v plain %q err %v", cred, plain, err)
	}
}

func TestCallbackRejectsReplayedExpiredOrForeignState(t *testing.T) {
	e := newConnEnv(t)
	if _, err := e.connect(t, "github", "inst1"); err != nil {
		t.Fatal(err)
	}
	replay := e.conn.state
	cases := map[string]func() (string, string){
		"replay": func() (string, string) { return "github", replay },
		"expired": func() (string, string) {
			if _, err := e.svc.Authorize(ctx, "acme", "github"); err != nil {
				t.Fatal(err)
			}
			e.now = e.now.Add(11 * time.Minute)
			return "github", e.conn.state
		},
		"foreign adapter": func() (string, string) {
			if _, err := e.svc.Authorize(ctx, "acme", "linear"); err != nil {
				t.Fatal(err)
			}
			return "github", e.conn.state
		},
		"missing": func() (string, string) { return "github", "" },
	}
	for name, prepare := range cases {
		calls := e.conn.completeCalls
		adapter, state := prepare()
		_, err := e.svc.Callback(ctx, adapter, map[string]string{"code": "c0de", "state": state})
		if !errors.Is(err, admin.ErrUnauthorized) || e.conn.completeCalls != calls {
			t.Errorf("%s: err = %v, complete calls %d -> %d", name, err, calls, e.conn.completeCalls)
		}
	}
	if conns, _ := e.svc.ListConnections(ctx, "acme"); len(conns) != 1 {
		t.Fatalf("connections = %+v", conns)
	}
}

func TestCallbackPassesAdapterErrorsThrough(t *testing.T) {
	e := newConnEnv(t)
	if _, err := e.svc.Authorize(ctx, "acme", "github"); err != nil {
		t.Fatal(err)
	}
	e.conn.completeErr = &admin.NotConnectedError{Reason: "an org owner must connect"}
	_, err := e.svc.Callback(ctx, "github", map[string]string{"state": e.conn.state})
	var nc *admin.NotConnectedError
	if !errors.Is(err, admin.ErrNotConnected) || !errors.As(err, &nc) || nc.Reason != "an org owner must connect" {
		t.Fatalf("err = %v", err)
	}
}

func TestCallbackExclusiveAcrossTenants(t *testing.T) {
	e := newConnEnv(t)
	if _, err := e.connect(t, "github", "inst1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateTenant(ctx, admin.Tenant{Slug: "beta", TrackerAdapter: "linear", CodeHostAdapter: "github"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authorize(ctx, "beta", "github"); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Callback(ctx, "github", map[string]string{"state": e.conn.state})
	if conns, _ := e.svc.ListConnections(ctx, "beta"); !errors.Is(err, admin.ErrConflict) || len(conns) != 0 {
		t.Fatalf("err = %v conns %+v", err, conns)
	}
}

func TestCallbackReconnectMarksActive(t *testing.T) {
	e := newConnEnv(t)
	first, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.store.UpdateConnectionCredentialIf(ctx, first.ID, e.store.conns[first.ID].c.UpdatedAt, e.store.conns[first.ID].cred, nil,
		admin.StatusNeedsReauth); err != nil || !ok {
		t.Fatal(ok, err)
	}
	again, err := e.connect(t, "linear", "ws1")
	if err != nil || again.ID != first.ID || again.Status != admin.StatusActive {
		t.Fatalf("again = %+v err %v", again, err)
	}
}

func TestTrackerSwitchBlockedWhileProjectsExist(t *testing.T) {
	e := newConnEnv(t)
	if _, err := e.connect(t, "linear", "ws1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.connect(t, "github", "inst1"); err != nil {
		t.Fatal(err)
	}
	prof, err := e.svc.GetProfile(ctx, "acme", e.store.profileID())
	if err != nil {
		t.Fatal(err)
	}
	proj, err := e.svc.CreateProject(ctx, admin.Project{TenantSlug: "acme", Name: "Res", TrackerKey: "RES", ProfileID: prof.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.connect(t, "linear", "ws2"); !errors.Is(err, admin.ErrInUse) {
		t.Fatalf("with project: err = %v", err)
	}
	if err := e.svc.DeleteProject(ctx, "acme", proj.ID, 0); err != nil {
		t.Fatal(err)
	}
	c, err := e.connect(t, "linear", "ws2")
	conns, _ := e.svc.ListConnections(ctx, "acme")
	if err != nil || len(conns) != 2 || conns[1].ID != c.ID || conns[1].ExternalID != "ws2" {
		t.Fatalf("err = %v conns %+v", err, conns)
	}
}

func TestFailedTrackerSwitchKeepsOldConnection(t *testing.T) {
	e := newConnEnv(t)
	old, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.CreateTenant(ctx, admin.Tenant{Slug: "beta", TrackerAdapter: "linear", CodeHostAdapter: "github"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authorize(ctx, "beta", "linear"); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte("plain-ws2"), Label: "WS2", ExternalID: "ws2"}
	if _, err := e.svc.Callback(ctx, "linear", map[string]string{"state": e.conn.state}); err != nil {
		t.Fatal(err)
	}
	changes := 0
	e.svc.OnChange(func(context.Context) error { changes++; return nil })
	if _, err := e.connect(t, "linear", "ws2"); !errors.Is(err, admin.ErrConflict) {
		t.Fatalf("err = %v", err)
	}
	conns, _ := e.svc.ListConnections(ctx, "acme")
	if len(conns) != 1 || conns[0].ID != old.ID || conns[0].Status != admin.StatusActive || changes != 0 {
		t.Fatalf("conns = %+v changes %d", conns, changes)
	}
}

func (m *memStore) profileID() uuid.UUID {
	for id := range m.profiles {
		return id
	}
	return uuid.Nil
}

func TestDeleteConnectionCallsDisconnectAndSoftDeletes(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "github", "inst1")
	if err != nil {
		t.Fatal(err)
	}
	changes := 0
	e.svc.OnChange(func(context.Context) error { changes++; return nil })
	if err := e.svc.DeleteConnection(ctx, "acme", c.ID); err != nil {
		t.Fatal(err)
	}
	if len(e.conn.disconnected) != 1 || string(e.conn.disconnected[0]) != "plain-inst1" || !e.store.conns[c.ID].dead || changes != 1 {
		t.Fatalf("disconnected %q dead %v changes %d", e.conn.disconnected, e.store.conns[c.ID].dead, changes)
	}
	if strings.Contains(e.logs.String(), "plain-inst1") || !strings.Contains(e.logs.String(), "provider down") {
		t.Fatalf("logs = %s", e.logs)
	}
	if _, err := e.svc.GetConnection(ctx, "acme", c.ID); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("get after delete: %v", err)
	}
}

func TestConnectionsUnavailableWithoutBoxOrConnector(t *testing.T) {
	svc := admin.NewService(newMemStore(), nil, nil, nil, "http://localhost:8088", time.Now, uuid.New, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if _, err := svc.Authorize(ctx, "acme", "github"); !errors.Is(err, admin.ErrUnavailable) {
		t.Fatalf("authorize: %v", err)
	}
	if _, err := svc.Callback(ctx, "github", map[string]string{"state": "x"}); !errors.Is(err, admin.ErrUnavailable) {
		t.Fatalf("callback: %v", err)
	}
}

func TestTrackerWorkspaceKeptWhileProjectsExist(t *testing.T) {
	e := newConnEnv(t)
	tracker, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.connect(t, "github", "inst1"); err != nil {
		t.Fatal(err)
	}
	proj, err := e.svc.CreateProject(ctx, admin.Project{TenantSlug: "acme", Name: "Res", TrackerKey: "RES", ProfileID: e.store.profileID()})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteConnection(ctx, "acme", tracker.ID); !errors.Is(err, admin.ErrProjectsExist) || len(e.conn.disconnected) != 0 {
		t.Fatalf("delete tracker with project: err = %v disconnected %d", err, len(e.conn.disconnected))
	}
	if err := e.store.DeleteConnection(ctx, "acme", tracker.ID); err != nil { // e.g. deleted before this rule existed
		t.Fatal(err)
	}
	if _, err := e.connect(t, "linear", "ws2"); !errors.Is(err, admin.ErrInUse) {
		t.Fatalf("other workspace after delete: err = %v", err)
	}
	same, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatalf("same workspace after delete: %v", err)
	}
	if err := e.svc.DeleteProject(ctx, "acme", proj.ID, 0); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteConnection(ctx, "acme", same.ID); err != nil {
		t.Fatalf("delete tracker without projects: %v", err)
	}
	if _, err := e.connect(t, "linear", "ws2"); err != nil {
		t.Fatalf("other workspace without projects: %v", err)
	}
}

func TestDeleteTenantDisconnectsAndRevokesEverything(t *testing.T) {
	e := newConnEnv(t)
	if _, err := e.connect(t, "linear", "ws1"); err != nil {
		t.Fatal(err)
	}
	gh, err := e.connect(t, "github", "inst1")
	if err != nil {
		t.Fatal(err)
	}
	due := e.now.Add(-time.Minute)
	if _, err := e.store.UpdateConnectionCredentialIf(ctx, gh.ID, e.store.conns[gh.ID].c.UpdatedAt, e.store.conns[gh.ID].cred, &due, admin.StatusActive); err != nil {
		t.Fatal(err)
	}
	_, plain, err := e.svc.IssueTokenFor(ctx, admin.Principal{Scope: admin.ScopeInstance, Role: admin.RoleAdmin}, "acme-admin", time.Hour, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteTenant(ctx, "acme", 0); err != nil {
		t.Fatal(err)
	}
	if got := e.conn.disconnected; len(got) != 2 || strings.Contains(e.logs.String(), "plain-") {
		t.Fatalf("disconnected %q logs %s", got, e.logs)
	}
	if _, err := e.svc.Authenticate(ctx, plain); !errors.Is(err, admin.ErrUnauthorized) {
		t.Fatalf("tenant token after delete: %v", err)
	}
	if claimed, _, _ := e.store.ClaimDueConnections(ctx, e.now, e.now.Add(time.Minute)); len(claimed) != 0 {
		t.Fatalf("claimed %+v", claimed)
	}
	if _, err := e.svc.CreateTenant(ctx, admin.Tenant{Slug: "beta", TrackerAdapter: "linear", CodeHostAdapter: "github"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authorize(ctx, "beta", "github"); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte("plain-inst1"), Label: "inst1", ExternalID: "inst1"}
	if _, err := e.svc.Callback(ctx, "github", map[string]string{"state": e.conn.state}); err != nil {
		t.Fatalf("other tenant connects same installation: %v", err)
	}
}

func TestRefusedTenantDeleteKeepsConnections(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "github", "inst1")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteTenant(ctx, "acme", 99); !errors.Is(err, admin.ErrVersionMismatch) {
		t.Fatalf("err = %v", err)
	}
	if len(e.conn.disconnected) != 0 || e.store.conns[c.ID].dead {
		t.Fatalf("disconnected %d dead %v", len(e.conn.disconnected), e.store.conns[c.ID].dead)
	}
}

func TestFormConnectStoresLikeCallbackAndSwitchesTracker(t *testing.T) {
	e := newConnEnv(t)
	e.conn.form = []admin.FormField{{Name: "token", Label: "Token", Secret: true, Required: true}}
	e.conn.completed = admin.Completed{Data: []byte("plain-ws1"), Label: "WS1", ExternalID: "ws1"}
	c, _, err := e.svc.FormConnect(ctx, "acme", "linear", map[string]string{"token": "t"})
	if err != nil || c.Kind != admin.KindTracker || c.Status != admin.StatusActive {
		t.Fatal(c, err)
	}
	e.conn.completed.ExternalID = "ws2"
	c2, _, err := e.svc.FormConnect(ctx, "acme", "linear", map[string]string{"token": "t"})
	if err != nil || c2.ID == c.ID {
		t.Fatal(c2, err)
	}
	if _, err := e.svc.GetConnection(ctx, "acme", c.ID); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("old tracker connection not replaced: %v", err)
	}
}

func TestFormConnectRejectsUnknownFieldBeforeAdapter(t *testing.T) {
	e := newConnEnv(t)
	e.conn.form = []admin.FormField{{Name: "token", Required: true}}
	_, _, err := e.svc.FormConnect(ctx, "acme", "github", map[string]string{"token": "t", "extra": "x"})
	var ve *admin.ValidationError
	if !errors.As(err, &ve) || ve.Fields[0].Field != "fields.extra" || e.conn.formCalls != 0 {
		t.Fatal(err, e.conn.formCalls)
	}
}

func TestFormConnectNamesFieldTheAdapterRefused(t *testing.T) {
	e := newConnEnv(t)
	e.conn.form = []admin.FormField{{Name: "token", Required: true}}
	e.conn.formErr = &admin.RejectedError{Reason: "field token: api scope required"}
	_, _, err := e.svc.FormConnect(ctx, "acme", "github", map[string]string{"token": "t"})
	var ve *admin.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v", err)
	}
	if want := []config.FieldError{{Field: "fields.token", Message: "api scope required"}}; !reflect.DeepEqual(ve.Fields, want) {
		t.Fatalf("fields = %+v, want %+v", ve.Fields, want)
	}
}

func TestFormConnectKeepsRefusalOfUnknownFieldGeneric(t *testing.T) {
	e := newConnEnv(t)
	e.conn.form = []admin.FormField{{Name: "token", Required: true}}
	e.conn.formErr = &admin.RejectedError{Reason: "field other: nope"}
	_, _, err := e.svc.FormConnect(ctx, "acme", "github", map[string]string{"token": "t"})
	var ve *admin.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v", err)
	}
	if want := []config.FieldError{{Field: "fields", Message: "field other: nope"}}; !reflect.DeepEqual(ve.Fields, want) {
		t.Fatalf("fields = %+v, want %+v", ve.Fields, want)
	}
}

// Review focus 5: OAuth for the same target (external_id) as a form
// connection is a reconnect of that connection, not a duplicate.
func TestOAuthReconnectReplacesFormConnection(t *testing.T) {
	e := newConnEnv(t)
	e.conn.form = []admin.FormField{{Name: "token", Label: "Token", Secret: true, Required: true}}
	e.conn.completed = admin.Completed{Data: []byte(`{"token":"form-token"}`), Label: "Form", ExternalID: "project:42"}
	form, created, err := e.svc.FormConnect(ctx, "acme", "github", map[string]string{"token": "t"})
	if err != nil || !created {
		t.Fatal(form, created, err)
	}
	refresh := e.now.Add(110 * time.Minute)

	if _, err := e.svc.Authorize(ctx, "acme", "github"); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte(`{"auth":"oauth","access":"a","refresh":"r"}`), RefreshAfter: &refresh, Label: "OAuth", ExternalID: "project:42"}
	oauth, err := e.svc.Callback(ctx, "github", map[string]string{"code": "c0de", "state": e.conn.state})
	if err != nil {
		t.Fatal(err)
	}

	all, err := e.svc.ListConnections(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	var codeHost []admin.Connection
	for _, c := range all {
		if c.Adapter == "github" {
			codeHost = append(codeHost, c)
		}
	}
	plain, err := e.box.Open(e.store.conns[form.ID].cred.KeyID, e.store.conns[form.ID].cred.Data)
	if oauth.ID != form.ID || len(codeHost) != 1 || oauth.Label != "OAuth" || oauth.Status != admin.StatusActive ||
		oauth.RefreshAfter == nil || !oauth.RefreshAfter.Equal(refresh) {
		t.Fatalf("oauth = %+v; code host connections %+v", oauth, codeHost)
	}
	if err != nil || string(plain) != `{"auth":"oauth","access":"a","refresh":"r"}` {
		t.Fatalf("stored credential %q err %v", plain, err)
	}
}
