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
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/config"
)

const (
	webhookSecretBytes = 32
	maxWebhookSecret   = 512 // characters
	hooksPath          = "/hooks/"
	webhookField       = "webhook"
	msgNoWebhooks      = "adapter does not support webhooks per connection"
	msgBadSecret       = "secret must be 1 to 512 characters without control characters"
)

// WebhookDelivery is one incoming webhook request as the adapter needs it:
// lower-case header names, Authorization only on the app-wide way.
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

// EnableWebhook sets or renews the connection's webhook secret and returns the
// URL the provider has to call. An empty secret is generated and returned as
// generated, the only place it is ever handed out; a supplied one (trimmed,
// 1-512 characters, no control characters) is never returned, as the tenant
// knows it. Both are stored sealed like credentials. An adapter without
// supports_connection_webhooks or a bad secret is a validation error on field
// webhook.
func (s *Service) EnableWebhook(ctx context.Context, tenant string, id uuid.UUID, secret string) (url, generated string, err error) {
	c, err := s.GetConnection(ctx, tenant, id)
	if err != nil {
		return "", "", err
	}
	if err := s.connectionsReady(); err != nil {
		return "", "", err
	}
	support, err := s.connector.WebhookSupport(ctx, c.Adapter, c.Kind)
	if err != nil {
		return "", "", err
	}
	if !support.Connection {
		return "", "", &ValidationError{Fields: []config.FieldError{{Field: webhookField, Message: msgNoWebhooks}}}
	}
	if secret == "" {
		raw := make([]byte, webhookSecretBytes)
		if _, err := rand.Read(raw); err != nil {
			return "", "", fmt.Errorf("webhook secret: %w", err)
		}
		secret = base64.RawURLEncoding.EncodeToString(raw)
		generated = secret
	} else if secret = strings.TrimSpace(secret); !validWebhookSecret(secret) {
		return "", "", &ValidationError{Fields: []config.FieldError{{Field: webhookField, Message: msgBadSecret}}}
	}
	sealed, err := s.box.Seal([]byte(secret))
	if err != nil {
		return "", "", err
	}
	if err := s.store.SetConnectionWebhook(ctx, tenant, id, &SealedCredential{KeyID: s.box.KeyID(), Data: sealed}); err != nil {
		return "", "", err
	}
	s.changed(ctx)
	return s.webhookURL(c), generated, nil
}

func validWebhookSecret(secret string) bool {
	if n := utf8.RuneCountInString(secret); n == 0 || n > maxWebhookSecret || !utf8.ValidString(secret) {
		return false
	}
	return !strings.ContainsFunc(secret, unicode.IsControl)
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

// appWebhookURL is the app-wide webhook URL of adapter, which adapters that
// register webhooks themselves (Jira Cloud) use; "" unless the public URL is
// https, as providers cannot reach anything else.
func (s *Service) appWebhookURL(adapter string) string {
	if !strings.HasPrefix(s.publicURL, "https://") {
		return ""
	}
	return strings.TrimRight(s.publicURL, "/") + hooksPath + url.PathEscape(adapter)
}

// ReceiveWebhook hands a delivery for connection id to its adapter and returns
// the events for routing. ErrNotFound unless the connection is live, active,
// of adapter, still assigned to its tenant and has a webhook, and the adapter
// supports webhooks per connection; ErrUnauthorized when the adapter rejects
// the signature.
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
	if err := s.supports(ctx, adapter, c.Kind, func(w WebhookSupport) bool { return w.Connection }); err != nil {
		return WebhookEvents{}, err
	}
	sealed, err := s.store.ConnectionWebhookSecret(ctx, id)
	if err != nil {
		return WebhookEvents{}, err
	}
	secret, err := s.box.Open(sealed.KeyID, sealed.Data)
	if err != nil {
		return WebhookEvents{}, fmt.Errorf("webhook secret of connection %s: %w", id, err)
	}
	return s.withCredential(ctx, adapter, c, string(secret), d)
}

// withCredential calls the adapter with c's credential and all the tenant's
// active ones of c's kind and returns the events for c. A delivery the
// adapter attributes to another connection is dropped: polling covers it.
func (s *Service) withCredential(ctx context.Context, adapter string, c Connection, secret string, d WebhookDelivery) (WebhookEvents, error) {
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
	res, err := s.connector.HandleWebhook(ctx, adapter, c.Kind, cred, all[c.Kind], secret, d.Headers, d.Body, d.QueryToken)
	if err != nil {
		return WebhookEvents{}, webhookErr(adapter, c.ID.String(), err)
	}
	if res.ExternalID != "" && res.ExternalID != c.ExternalID {
		s.log.Debug("webhook for another connection dropped", "adapter", adapter, "connection", c.ID)
		return WebhookEvents{}, nil
	}
	return s.received(ctx, c, res.Tracker, res.CodeHost)
}

// supports is ErrNotFound unless way holds for the adapter's webhook support.
func (s *Service) supports(ctx context.Context, adapter, kind string, way func(WebhookSupport) bool) error {
	support, err := s.connector.WebhookSupport(ctx, adapter, kind)
	if err != nil {
		return err
	}
	if !way(support) {
		return fmt.Errorf("webhook way of %s: %w", adapter, ErrNotFound)
	}
	return nil
}

// ReceiveAppWebhook handles a delivery of an app-wide webhook in up to two
// steps: the adapter verifies it with its own secret and names the connection
// by external id; if it needs the connection's credential to build the
// events, it is called again with it. A delivery for no usable connection is
// ignored (empty events, no error, no second call). ErrNotFound when the
// adapter does not support app-wide webhooks.
func (s *Service) ReceiveAppWebhook(ctx context.Context, adapter string, d WebhookDelivery) (WebhookEvents, error) {
	if err := s.connectionsReady(); err != nil {
		return WebhookEvents{}, err
	}
	kind, err := s.assignedKind(ctx, adapter)
	if err != nil || kind == "" {
		return WebhookEvents{}, err
	}
	if err := s.supports(ctx, adapter, kind, func(w WebhookSupport) bool { return w.App }); err != nil {
		return WebhookEvents{}, err
	}
	res, err := s.connector.HandleWebhook(ctx, adapter, kind, nil, nil, "", d.Headers, d.Body, d.QueryToken)
	if err != nil {
		return WebhookEvents{}, webhookErr(adapter, "(app-wide)", err)
	}
	if res.ExternalID == "" {
		return WebhookEvents{}, nil
	}
	c, err := s.store.ConnectionByExternalID(ctx, adapter, res.ExternalID)
	if errors.Is(err, ErrNotFound) || err == nil && (!s.usable(ctx, c, adapter) || c.Kind != kind) {
		return WebhookEvents{}, nil
	}
	if err != nil {
		return WebhookEvents{}, err
	}
	if res.NeedsCredential {
		return s.withCredential(ctx, adapter, c, "", d)
	}
	return s.received(ctx, c, res.Tracker, res.CodeHost)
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
