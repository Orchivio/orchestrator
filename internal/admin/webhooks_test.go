package admin_test

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/orchivio/orchestrator/internal/admin"
)

func TestEnableWebhookReturnsSecretOnce(t *testing.T) {
	e := newConnEnv(t)
	c, err := e.connect(t, "linear", "ws1")
	if err != nil {
		t.Fatal(err)
	}

	url, secret, err := e.svc.EnableWebhook(ctx, "acme", c.ID)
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
	_, renewed, err := e.svc.EnableWebhook(ctx, "acme", c.ID)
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
	if _, _, err := e.svc.EnableWebhook(ctx, "acme", c.ID); err != nil {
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
	if _, _, err := e.svc.EnableWebhook(ctx, "other", c.ID); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("foreign tenant: %v", err)
	}
	if err := e.svc.DisableWebhook(ctx, "acme", uuid.New()); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if e.store.conns[c.ID].webhook != nil {
		t.Fatal("secret stored for a foreign tenant")
	}
}
