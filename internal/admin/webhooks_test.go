package admin_test

import (
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/admin"
)

func TestEnableWebhookReturnsSecretOnce(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}

	url, secret, err := e.svc.EnableWebhook(ctx, "acme", c.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	if url != "http://localhost:8088/hooks/linear/"+c.ID.String() {
		t.Fatalf("url = %q", url)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(raw) != 32 {
		t.Fatalf("secret %q: %d bytes, %v", secret, len(raw), err)
	}
	stored := e.store.conns[c.ID].webhook
	if stored == nil || strings.Contains(string(stored.Data), secret) {
		t.Fatalf("stored = %+v", stored)
	}
	if plain, err := e.box.Open(stored.KeyID, stored.Data); err != nil || string(plain) != secret {
		t.Fatalf("sealed secret opens to %q, %v", plain, err)
	}
	got, err := e.svc.GetConnection(ctx, "acme", c.ID)
	if err != nil || !got.WebhookConfigured {
		t.Fatalf("connection = %+v, %v", got, err)
	}
	_, renewed, err := e.svc.EnableWebhook(ctx, "acme", c.ID, "")
	if err != nil || renewed == secret {
		t.Fatalf("renewed = %q, %v", renewed, err)
	}
	if strings.Contains(e.logs.String(), secret) || strings.Contains(e.logs.String(), renewed) {
		t.Fatal("secret logged")
	}
}

func TestDisableWebhookRemovesSecret(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.EnableWebhook(ctx, "acme", c.ID, ""); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.DisableWebhook(ctx, "acme", c.ID); err != nil {
		t.Fatal(err)
	}

	if got, _ := e.svc.GetConnection(ctx, "acme", c.ID); got.WebhookConfigured || e.store.conns[c.ID].webhook != nil {
		t.Fatalf("connection = %+v", got)
	}
}

func TestWebhookOfForeignOrUnknownConnectionIsNotFound(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.EnableWebhook(ctx, "other", c.ID, ""); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("foreign tenant: %v", err)
	}
	if err := e.svc.DisableWebhook(ctx, "acme", uuid.New()); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if e.store.conns[c.ID].webhook != nil {
		t.Fatal("secret stored for a foreign tenant")
	}
}

func externalIDs(evs []*pluginv1.CodeHostEvent) []string {
	var ids []string
	for _, ev := range evs {
		ids = append(ids, ev.GetExternalId())
	}
	return ids
}

func TestReceiveAppWebhookTwoSteps(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "github", "org-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.connect(t, "github", "org-2"); err != nil {
		t.Fatal(err)
	}
	connectBeta(t, e, "org-3")
	e.conn.hookStep1 = admin.WebhookResult{ExternalID: "org-1", NeedsCredential: true}
	e.conn.hookStep2 = admin.WebhookResult{ExternalID: "org-1", CodeHost: []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}}

	evs, err := e.svc.ReceiveAppWebhook(ctx, "github", admin.WebhookDelivery{Body: []byte("{}")})

	if err != nil || evs.Tenant != "acme" || !slices.Equal(externalIDs(evs.CodeHost), []string{"r1"}) {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	if e.store.conns[c.ID].c.WebhookLastReceivedAt == nil {
		t.Fatal("last receipt not recorded")
	}
	calls := e.conn.hookCalls
	if len(calls) != 2 || calls[0].cred != "" || calls[0].creds != nil || calls[0].secret != "" {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[1].cred != "plain-org-1" || calls[1].secret != "" ||
		!slices.Equal(slices.Sorted(slices.Values(calls[1].creds)), []string{"plain-org-1", "plain-org-2"}) {
		t.Fatalf("step 2 = %+v", calls[1])
	}
}

// connectBeta connects github externalID for a second tenant beta that also
// assigns github as its code host.
func connectBeta(t *testing.T, e *connEnv, externalID string) {
	t.Helper()
	if _, err := e.store.GetTenant(ctx, "beta"); errors.Is(err, admin.ErrNotFound) {
		if _, err := e.svc.CreateTenant(ctx, admin.Tenant{Slug: "beta", DisplayName: "Beta", TrackerAdapter: "linear", CodeHostAdapter: "github"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Authorize(ctx, "beta", "github"); err != nil {
		t.Fatal(err)
	}
	e.conn.completed = admin.Completed{Data: []byte("plain-" + externalID), Label: "Label " + externalID, ExternalID: externalID}
	if _, err := e.svc.Callback(ctx, "github", map[string]string{"code": "c0de", "state": e.conn.state}); err != nil {
		t.Fatal(err)
	}
}

func TestReceiveAppWebhook(t *testing.T) {
	events := []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}
	twoSteps := admin.WebhookResult{ExternalID: "org-1", NeedsCredential: true}
	for _, tc := range []struct {
		name          string
		step1         admin.WebhookResult
		noApp, noConn bool
		setup         func(t *testing.T, e *connEnv, c admin.Connection)
		wantErr       error
		wantEvents    []string
		wantCalls     int
	}{
		{name: "UnknownExternalID", step1: admin.WebhookResult{ExternalID: "org-gone", NeedsCredential: true}, wantCalls: 1},
		{name: "Unsupported", step1: admin.WebhookResult{ExternalID: "org-1", CodeHost: events}, noApp: true, wantErr: admin.ErrNotFound},
		{name: "SingleStep", step1: admin.WebhookResult{ExternalID: "org-1", CodeHost: events}, noConn: true, wantEvents: []string{"r1"}, wantCalls: 1},
		{name: "TwoSteps", step1: twoSteps, wantEvents: []string{"step2"}, wantCalls: 2},
		{name: "NeedsReauth", step1: twoSteps, wantCalls: 1, setup: func(t *testing.T, e *connEnv, c admin.Connection) {
			stored := e.store.conns[c.ID]
			if ok, err := e.store.UpdateConnectionCredentialIf(ctx, c.ID, stored.c.UpdatedAt, stored.cred, nil, admin.StatusNeedsReauth); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}},
		{name: "TenantNoLongerAssignsAdapter", step1: twoSteps, wantCalls: 1, setup: func(t *testing.T, e *connEnv, _ admin.Connection) {
			connectBeta(t, e, "org-3") // beta keeps github assigned, so step 1 runs
			tn := e.store.tenants["acme"]
			tn.CodeHostAdapter = "gitlab"
			e.store.tenants["acme"] = tn
		}},
		{name: "Step2OtherExternalID", step1: twoSteps, wantCalls: 2, setup: func(_ *testing.T, e *connEnv, _ admin.Connection) {
			e.conn.hookStep2.ExternalID = "org-2"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnEnv(t)
			c, err := e.connect(t, "github", "org-1")
			if err != nil {
				t.Fatal(err)
			}
			e.conn.hookStep1, e.conn.noAppWebhooks, e.conn.noWebhooks = tc.step1, tc.noApp, tc.noConn
			e.conn.hookStep2 = admin.WebhookResult{ExternalID: "org-1", CodeHost: []*pluginv1.CodeHostEvent{{ExternalId: "step2"}}}
			if tc.setup != nil {
				tc.setup(t, e, c)
			}

			evs, err := e.svc.ReceiveAppWebhook(ctx, "github", admin.WebhookDelivery{Body: []byte("{}")})

			if !errors.Is(err, tc.wantErr) || !slices.Equal(externalIDs(evs.CodeHost), tc.wantEvents) {
				t.Fatalf("events = %+v, err = %v", evs, err)
			}
			if len(e.conn.hookCalls) != tc.wantCalls {
				t.Fatalf("calls = %+v", e.conn.hookCalls)
			}
		})
	}
}

func TestReceiveWebhookUnsupported(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.EnableWebhook(ctx, "acme", c.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.conn.noWebhooks = true

	_, err = e.svc.ReceiveWebhook(ctx, "linear", c.ID, admin.WebhookDelivery{Body: []byte("{}")})

	if !errors.Is(err, admin.ErrNotFound) || len(e.conn.hookCalls) != 0 {
		t.Fatalf("err = %v, calls = %+v", err, e.conn.hookCalls)
	}
}

func TestReceiveWebhookDropsOtherConnectionsExternalID(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "github", "org-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.EnableWebhook(ctx, "acme", c.ID, ""); err != nil {
		t.Fatal(err)
	}
	e.conn.hookStep2 = admin.WebhookResult{ExternalID: "org-2", CodeHost: []*pluginv1.CodeHostEvent{{ExternalId: "r1"}}}

	evs, err := e.svc.ReceiveWebhook(ctx, "github", c.ID, admin.WebhookDelivery{Body: []byte("{}")})

	if err != nil || len(evs.CodeHost) != 0 || e.store.conns[c.ID].c.WebhookLastReceivedAt != nil {
		t.Fatalf("events = %+v, %v", evs, err)
	}
}

func TestEnableWebhookSuppliedSecret(t *testing.T) {
	for _, tc := range []struct {
		name, secret, wantStored   string
		wantInvalid, wantGenerated bool
	}{
		{name: "trimmed", secret: " s3cret\n", wantStored: "s3cret"},
		{name: "control character", secret: "a\x00b", wantInvalid: true},
		{name: "too long", secret: strings.Repeat("x", 513), wantInvalid: true},
		{name: "only whitespace", secret: " \t\n", wantInvalid: true},
		{name: "longest", secret: strings.Repeat("ä", 512), wantStored: strings.Repeat("ä", 512)},
		{name: "empty generates", secret: "", wantGenerated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newConnEnv(t)
			c, err := e.connect(t, "linear", "ws1")
			if err != nil {
				t.Fatal(err)
			}

			url, generated, err := e.svc.EnableWebhook(ctx, "acme", c.ID, tc.secret)

			if tc.wantInvalid {
				var ve *admin.ValidationError
				if !errors.As(err, &ve) || !hasField(ve, "webhook") || e.store.conns[c.ID].webhook != nil {
					t.Fatalf("err = %v", err)
				}
				if strings.Contains(err.Error(), tc.secret) {
					t.Fatal("error leaks the secret")
				}
				return
			}
			if err != nil || url != "http://localhost:8088/hooks/linear/"+c.ID.String() {
				t.Fatalf("url = %q, %v", url, err)
			}
			if tc.wantGenerated != (generated != "") {
				t.Fatalf("generated = %q", generated)
			}
			want := tc.wantStored
			if tc.wantGenerated {
				want = generated
			}
			stored := e.store.conns[c.ID].webhook
			if plain, err := e.box.Open(stored.KeyID, stored.Data); err != nil || string(plain) != want {
				t.Fatalf("sealed secret opens to %q, %v", plain, err)
			}
		})
	}
}

func TestCompleteConnectPassesWebhookURL(t *testing.T) {
	for publicURL, want := range map[string]string{
		"https://o.example":     "https://o.example/hooks/jira-cloud",
		"https://o.example/":    "https://o.example/hooks/jira-cloud",
		"http://localhost:8088": "",
	} {
		t.Run(publicURL, func(t *testing.T) {
			e := newConnEnvAt(t, publicURL)
			useJiraCloud(e)

			if _, err := e.connect(t, "jira-cloud", "site-1"); err != nil {
				t.Fatal(err)
			}

			if e.conn.webhookURL != want {
				t.Fatalf("webhook url = %q, want %q", e.conn.webhookURL, want)
			}
		})
	}
}

func TestRefreshPassesWebhookURL(t *testing.T) {
	for publicURL, want := range map[string]string{
		"https://o.example":     "https://o.example/hooks/jira-cloud",
		"http://localhost:8088": "",
	} {
		t.Run(publicURL, func(t *testing.T) {
			e := newConnEnvAt(t, publicURL)
			useJiraCloud(e)
			e.dueConnection(t, "jira-cloud", "site-1")
			e.conn.webhookURL = "unset"
			e.conn.refreshed = admin.Completed{Data: []byte("plain-renewed")}

			if err := e.svc.RefreshDue(ctx); err != nil {
				t.Fatal(err)
			}

			if len(e.conn.refreshedWith) != 1 || e.conn.webhookURL != want {
				t.Fatalf("refreshes = %d, webhook url = %q, want %q", len(e.conn.refreshedWith), e.conn.webhookURL, want)
			}
		})
	}
}

// useJiraCloud makes jira-cloud acme's tracker adapter.
func useJiraCloud(e *connEnv) {
	tn := e.store.tenants["acme"]
	tn.TrackerAdapter = "jira-cloud"
	e.store.tenants["acme"] = tn
}
