package admin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/config"
)

const (
	webhookSecretBytes = 32
	hooksPath          = "/hooks/"
	webhookField       = "webhook"
	msgNoWebhooks      = "adapter does not support webhooks"
)

// WebhookDelivery is one incoming webhook request as the adapter needs it:
// lower-case header names, no Authorization header.
type WebhookDelivery struct {
	Headers    map[string]string
	Body       []byte
	QueryToken string
}

// WebhookEvents are the events of a delivery and the tenant they belong to;
// empty when the delivery is ignored.
type WebhookEvents struct {
	Tenant   string
	Tracker  []*pluginv1.TrackerEvent
	CodeHost []*pluginv1.CodeHostEvent
}

// EnableWebhook creates or renews the connection's webhook secret and returns
// it with the URL the provider has to call. This is the only place the secret
// is ever handed out; it is stored sealed like credentials. An adapter without
// supports_webhooks is a validation error on field webhook.
//
// App-wide adapters (one webhook for all connections, e.g. a GitHub App) have
// no capability to tell them apart, so they are not refused here; instead
// ReceiveWebhook drops a delivery whose external id names another connection.
func (s *Service) EnableWebhook(ctx context.Context, tenant string, id uuid.UUID) (url, secret string, err error) {
	c, err := s.GetConnection(ctx, tenant, id)
	if err != nil {
		return "", "", err
	}
	if err := s.connectionsReady(); err != nil {
		return "", "", err
	}
	supported, err := s.connector.SupportsWebhooks(ctx, c.Adapter, c.Kind)
	if err != nil {
		return "", "", err
	}
	if !supported {
		return "", "", &ValidationError{Fields: []config.FieldError{{Field: webhookField, Message: msgNoWebhooks}}}
	}
	raw := make([]byte, webhookSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("webhook secret: %w", err)
	}
	secret = base64.RawURLEncoding.EncodeToString(raw)
	sealed, err := s.box.Seal([]byte(secret))
	if err != nil {
		return "", "", err
	}
	if err := s.store.SetConnectionWebhook(ctx, tenant, id, &SealedCredential{KeyID: s.box.KeyID(), Data: sealed}); err != nil {
		return "", "", err
	}
	s.changed(ctx)
	return s.webhookURL(c), secret, nil
}

// DisableWebhook removes the connection's webhook secret; deliveries for it
// are refused from then on and polling returns to its normal pace.
func (s *Service) DisableWebhook(ctx context.Context, tenant string, id uuid.UUID) error {
	if _, err := s.GetConnection(ctx, tenant, id); err != nil {
		return err
	}
	if err := s.store.SetConnectionWebhook(ctx, tenant, id, nil); err != nil {
		return err
	}
	s.changed(ctx)
	return nil
}

func (s *Service) webhookURL(c Connection) string {
	return strings.TrimRight(s.publicURL, "/") + hooksPath + url.PathEscape(c.Adapter) + "/" + c.ID.String()
}

// ReceiveWebhook hands a delivery for connection id to its adapter and returns
// the events for routing. ErrNotFound unless the connection is live, active,
// of adapter, still assigned to its tenant and has a webhook; ErrUnauthorized
// when the adapter rejects the signature.
func (s *Service) ReceiveWebhook(ctx context.Context, adapter string, id uuid.UUID, d WebhookDelivery) (WebhookEvents, error) {
	if err := s.connectionsReady(); err != nil {
		return WebhookEvents{}, err
	}
	c, err := s.store.ConnectionByID(ctx, id)
	if err != nil {
		return WebhookEvents{}, err
	}
	if !s.usable(ctx, c, adapter) || !c.WebhookConfigured {
		return WebhookEvents{}, fmt.Errorf("webhook of connection %s: %w", id, ErrNotFound)
	}
	sealed, err := s.store.ConnectionWebhookSecret(ctx, id)
	if err != nil {
		return WebhookEvents{}, err
	}
	secret, err := s.box.Open(sealed.KeyID, sealed.Data)
	if err != nil {
		return WebhookEvents{}, fmt.Errorf("webhook secret of connection %s: %w", id, err)
	}
	cred, err := s.openCredential(ctx, c)
	if err != nil {
		return WebhookEvents{}, err
	}
	t, err := s.store.GetTenant(ctx, c.TenantSlug)
	if err != nil {
		return WebhookEvents{}, err
	}
	all, err := s.activeCredentials(ctx, t)
	if err != nil {
		return WebhookEvents{}, err
	}
	tracker, codeHost, externalID, err := s.connector.HandleWebhook(ctx, adapter, c.Kind, cred, all[c.Kind], string(secret), d.Headers, d.Body, d.QueryToken)
	if err != nil {
		return WebhookEvents{}, webhookErr(adapter, id.String(), err)
	}
	if externalID != "" && externalID != c.ExternalID {
		// e.g. an app-wide adapter verifying with its own secret: the
		// delivery is about another connection, which polling covers.
		s.log.Debug("webhook for another connection dropped", "adapter", adapter, "connection", id)
		return WebhookEvents{}, nil
	}
	return s.received(ctx, c, tracker, codeHost)
}

// ReceiveAppWebhook handles a delivery of an app-wide webhook: the adapter
// names the connection by external id. A delivery for no usable connection is
// ignored (empty events, no error).
func (s *Service) ReceiveAppWebhook(ctx context.Context, adapter string, d WebhookDelivery) (WebhookEvents, error) {
	if err := s.connectionsReady(); err != nil {
		return WebhookEvents{}, err
	}
	kind, err := s.assignedKind(ctx, adapter)
	if err != nil || kind == "" {
		return WebhookEvents{}, err
	}
	tracker, codeHost, externalID, err := s.connector.HandleWebhook(ctx, adapter, kind, nil, nil, "", d.Headers, d.Body, d.QueryToken)
	if err != nil {
		return WebhookEvents{}, webhookErr(adapter, "(app-wide)", err)
	}
	if externalID == "" {
		return WebhookEvents{}, nil
	}
	c, err := s.store.ConnectionByExternalID(ctx, adapter, externalID)
	if errors.Is(err, ErrNotFound) || err == nil && (!s.usable(ctx, c, adapter) || c.Kind != kind) {
		return WebhookEvents{}, nil
	}
	if err != nil {
		return WebhookEvents{}, err
	}
	return s.received(ctx, c, tracker, codeHost)
}

// usable reports whether c is active, belongs to adapter (compared in
// constant time) and its tenant still assigns adapter to c's kind.
func (s *Service) usable(ctx context.Context, c Connection, adapter string) bool {
	if c.Status != StatusActive || subtle.ConstantTimeCompare([]byte(c.Adapter), []byte(adapter)) != 1 {
		return false
	}
	t, err := s.store.GetTenant(ctx, c.TenantSlug)
	return err == nil && kindOf(t, c.Adapter) == c.Kind
}

// assignedKind is the kind some tenant assigns adapter to, "" if none does.
// ponytail: scans all tenants per app-wide delivery; index by adapter if tenants grow into thousands.
func (s *Service) assignedKind(ctx context.Context, adapter string) (string, error) {
	tenants, err := s.store.ListTenants(ctx)
	if err != nil {
		return "", err
	}
	for _, t := range tenants {
		if kind := kindOf(t, adapter); kind != "" {
			return kind, nil
		}
	}
	return "", nil
}

// received records the delivery time, which slows down polling, and returns the events.
func (s *Service) received(ctx context.Context, c Connection, tracker []*pluginv1.TrackerEvent,
	codeHost []*pluginv1.CodeHostEvent) (WebhookEvents, error) {
	if err := s.store.TouchConnectionWebhook(ctx, c.ID, s.now()); err != nil {
		return WebhookEvents{}, err
	}
	if c.Kind == KindTracker {
		codeHost = nil
	} else {
		tracker = nil
	}
	return WebhookEvents{Tenant: c.TenantSlug, Tracker: tracker, CodeHost: codeHost}, nil
}

// webhookErr turns a rejected signature into ErrUnauthorized; the adapter's
// explanation of a refused payload stays a RejectedError.
func webhookErr(adapter, connection string, err error) error {
	var rejected *RejectedError
	if errors.Is(err, ErrCredentialRejected) && !errors.As(err, &rejected) {
		return fmt.Errorf("webhook for %s connection %s: %w", adapter, connection, ErrUnauthorized)
	}
	return fmt.Errorf("webhook for %s connection %s: %w", adapter, connection, err)
}
