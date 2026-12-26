package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/config"
)

const (
	stateTTL     = 10 * time.Minute
	stateBytes   = 32
	callbackPath = "/oauth/callback/"
)

var (
	ErrUnavailable        = errors.New("connections unavailable")        // 503: not configured or adapter unreachable
	ErrAdapter            = errors.New("adapter failed")                 // 502: adapter answered with an error
	ErrCredentialRejected = errors.New("credential rejected by adapter") // grpc Unauthenticated/PermissionDenied/InvalidArgument
	ErrNotConnected       = errors.New("not connected")                  // grpc FailedPrecondition
)

// NotConnectedError is ErrNotConnected with the adapter's explanation, which
// may be shown to the user (e.g. an org owner has to approve).
type NotConnectedError struct{ Reason string }

func (e *NotConnectedError) Error() string        { return "not connected: " + e.Reason }
func (e *NotConnectedError) Is(target error) bool { return target == ErrNotConnected }

// RejectedError is ErrCredentialRejected with the adapter's explanation of a
// refused permission or invalid input (PermissionDenied, InvalidArgument),
// which may be shown to the user (e.g. only an organization admin can connect).
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string        { return "rejected: " + e.Reason }
func (e *RejectedError) Is(target error) bool { return target == ErrCredentialRejected }

// Completed is a credential handed out by an adapter; Data is opaque.
type Completed struct {
	Data              []byte
	RefreshAfter      *time.Time
	Label, ExternalID string
}

// FormField is one input of an adapter's connect form; Secret fields are never echoed.
type FormField struct {
	Name, Label      string
	Secret, Required bool
}

// WebhookSupport says which ways of webhook delivery an adapter accepts:
// Connection is POST /hooks/{adapter}/{id} with a per-connection secret, App
// the app-wide POST /hooks/{adapter} verified with the adapter's own secret.
type WebhookSupport struct{ Connection, App bool }

// WebhookResult is an adapter's answer to a webhook delivery. NeedsCredential
// asks for a second call with the credential of the connection ExternalID
// names (app-wide step 1 of adapters that read the object back).
type WebhookResult struct {
	Tracker         []*pluginv1.TrackerEvent
	CodeHost        []*pluginv1.CodeHostEvent
	ExternalID      string
	NeedsCredential bool
}

// Connector talks to the adapters named in ORCHIVIO_ADAPTERS; kind selects
// the tracker or code host service of the adapter.
type Connector interface {
	BeginConnect(ctx context.Context, adapter, kind, tenant, redirectURI, state string) (string, error)
	// CompleteConnect and Refresh pass webhookURL, the app-wide webhook URL
	// ("" unless public https), to adapters that register webhooks themselves.
	CompleteConnect(ctx context.Context, adapter, kind, redirectURI, webhookURL string, query map[string]string) (Completed, error)
	// Form lists the fields the adapter wants for connecting by form; empty means OAuth only.
	Form(ctx context.Context, adapter, kind string) ([]FormField, error)
	// CompleteForm connects with the filled-in fields; errors never contain the values.
	CompleteForm(ctx context.Context, adapter, kind string, fields map[string]string) (Completed, error)
	Refresh(ctx context.Context, adapter, kind string, data []byte, refreshAfter *time.Time, webhookURL string) (Completed, error)
	Disconnect(ctx context.Context, adapter, kind string, data []byte) error
	CheckAccess(ctx context.Context, adapter, kind string, creds [][]byte, items []string) ([]string, error)
	// WebhookSupport reports the adapter's supports_connection_webhooks and
	// supports_app_webhooks capabilities.
	WebhookSupport(ctx context.Context, adapter, kind string) (WebhookSupport, error)
	// HandleWebhook lets the adapter verify and translate a webhook delivery; cred
	// is the connection's credential, creds all of the tenant's active ones of
	// kind (as streams get them, e.g. for loop guards). Per connection, secret
	// is set too; app-wide step 1 has neither, step 2 cred and creds but no
	// secret. A bad signature is ErrCredentialRejected.
	HandleWebhook(ctx context.Context, adapter, kind string, cred []byte, creds [][]byte, secret string, headers map[string]string, body []byte,
		queryToken string) (WebhookResult, error)
}

func (s *Service) connectionsReady() error {
	if s.box == nil || s.connector == nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Service) redirectURI(adapter string) string {
	return strings.TrimRight(s.publicURL, "/") + callbackPath + url.PathEscape(adapter)
}

// kindOf is the kind the tenant assigned adapter to, or "" if it did not.
func kindOf(t Tenant, adapter string) string {
	switch adapter {
	case t.TrackerAdapter:
		return KindTracker
	case t.CodeHostAdapter:
		return KindCodeHost
	}
	return ""
}

func hashState(state string) []byte {
	sum := sha256.Sum256([]byte(state))
	return sum[:]
}

// Authorize starts connecting tenant to adapter and returns the provider URL
// the browser has to visit. The state is stored only as its hash.
func (s *Service) Authorize(ctx context.Context, tenant, adapter string) (string, error) {
	if err := s.connectionsReady(); err != nil {
		return "", err
	}
	t, err := s.store.GetTenant(ctx, tenant)
	if err != nil {
		return "", err
	}
	kind := kindOf(t, adapter)
	if kind == "" {
		return "", invalid([]config.FieldError{{Field: "adapter", Message: "not assigned to tenant " + quote(tenant)}})
	}
	raw := make([]byte, stateBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("oauth state: %w", err)
	}
	state := base64.RawURLEncoding.EncodeToString(raw)
	if err := s.store.CreateOAuthState(ctx, hashState(state), tenant, adapter, kind, s.now().Add(stateTTL)); err != nil {
		return "", err
	}
	u, err := s.connector.BeginConnect(ctx, adapter, kind, tenant, s.redirectURI(adapter), state)
	if err != nil {
		return "", fmt.Errorf("%w: begin connect at %s: %w", ErrAdapter, adapter, err)
	}
	return u, nil
}

// Callback finishes a connection from the provider's redirect. The single-use
// state is the only authorization; any problem with it is ErrUnauthorized.
func (s *Service) Callback(ctx context.Context, adapter string, query map[string]string) (Connection, error) {
	if err := s.connectionsReady(); err != nil {
		return Connection{}, err
	}
	tenant, kind, err := s.consumeState(ctx, adapter, query["state"])
	if err != nil {
		return Connection{}, err
	}
	done, err := s.connector.CompleteConnect(ctx, adapter, kind, s.redirectURI(adapter), s.appWebhookURL(adapter), query)
	if err != nil {
		return Connection{}, fmt.Errorf("complete connect at %s for tenant %s: %w", adapter, tenant, err)
	}
	saved, _, err := s.storeCompleted(ctx, tenant, kind, adapter, done)
	return saved, err
}

// storeCompleted seals and saves a connection the adapter completed; for a
// tracker it switches workspaces like switchTracker. A connection to the same
// external id is reconnected in place (created is false then).
func (s *Service) storeCompleted(ctx context.Context, tenant, kind, adapter string, done Completed) (saved Connection, created bool, err error) {
	if done.ExternalID == "" {
		return Connection{}, false, fmt.Errorf("%w: %s returned no external id", ErrAdapter, adapter)
	}
	sealed, err := s.box.Seal(done.Data)
	if err != nil {
		return Connection{}, false, err
	}
	c := Connection{ID: s.newID(), TenantSlug: tenant, Kind: kind, Adapter: adapter, ExternalID: done.ExternalID,
		Label: done.Label, Status: StatusActive, RefreshAfter: done.RefreshAfter}
	cred := SealedCredential{KeyID: s.box.KeyID(), Data: sealed}
	if kind == KindTracker {
		saved, err = s.switchTracker(ctx, c, cred)
	} else {
		saved, err = s.store.SaveConnection(ctx, c, cred)
	}
	if err != nil {
		return Connection{}, false, err
	}
	s.changed(ctx)
	return saved, saved.ID == c.ID, nil
}

// ConnectForm is the form tenant fills in to connect adapter; ErrNotFound if
// the adapter only connects through OAuth.
func (s *Service) ConnectForm(ctx context.Context, tenant, adapter string) ([]FormField, error) {
	fields, _, err := s.formFor(ctx, tenant, adapter)
	return fields, err
}

func (s *Service) formFor(ctx context.Context, tenant, adapter string) ([]FormField, string, error) {
	if err := s.connectionsReady(); err != nil {
		return nil, "", err
	}
	t, err := s.store.GetTenant(ctx, tenant)
	if err != nil {
		return nil, "", err
	}
	kind := kindOf(t, adapter)
	if kind == "" {
		return nil, "", invalid([]config.FieldError{{Field: "adapter", Message: "not assigned to tenant " + quote(tenant)}})
	}
	fields, err := s.connector.Form(ctx, adapter, kind)
	if err != nil {
		return nil, "", fmt.Errorf("form of %s: %w", adapter, err)
	}
	if len(fields) == 0 {
		return nil, "", fmt.Errorf("adapter %s has no connect form: %w", adapter, ErrNotFound)
	}
	return fields, kind, nil
}

// FormConnect connects tenant to adapter with the form values and stores the
// result like Callback. Missing or unknown fields are refused before the
// adapter is called; the adapter's refusal of the values is a field problem.
// A connection to the same external id is replaced like in Callback; created
// tells whether a new one was made.
func (s *Service) FormConnect(ctx context.Context, tenant, adapter string, fields map[string]string) (c Connection, created bool, err error) {
	form, kind, err := s.formFor(ctx, tenant, adapter)
	if err != nil {
		return Connection{}, false, err
	}
	if err := invalid(checkFormValues(form, fields)); err != nil {
		return Connection{}, false, err
	}
	done, err := s.connector.CompleteForm(ctx, adapter, kind, fields)
	var rejected *RejectedError
	switch {
	case errors.As(err, &rejected):
		return Connection{}, false, invalid([]config.FieldError{refusedField(form, rejected.Reason)})
	case errors.Is(err, ErrCredentialRejected): // Unauthenticated: the adapter's text is not shown
		return Connection{}, false, invalid([]config.FieldError{{Field: "fields", Message: "the adapter rejected the credentials"}})
	case err != nil:
		return Connection{}, false, fmt.Errorf("complete form at %s for tenant %s: %w", adapter, tenant, err)
	}
	return s.storeCompleted(ctx, tenant, kind, adapter, done)
}

// refusedFieldPattern matches the adapters' "field <name>: <why>" and
// "field <name> <why>" refusals.
var refusedFieldPattern = regexp.MustCompile(`^field ([A-Za-z0-9_]+):? (.+)$`)

// refusedField names the form field an adapter refusal is about, or the
// generic "fields" when the refusal names none of the form's fields.
func refusedField(form []FormField, reason string) config.FieldError {
	if m := refusedFieldPattern.FindStringSubmatch(reason); m != nil &&
		slices.ContainsFunc(form, func(f FormField) bool { return f.Name == m[1] }) {
		return config.FieldError{Field: "fields." + m[1], Message: m[2]}
	}
	return config.FieldError{Field: "fields", Message: reason}
}

func checkFormValues(form []FormField, values map[string]string) []config.FieldError {
	var problems []config.FieldError
	known := map[string]bool{}
	var unknown []string
	for _, f := range form {
		known[f.Name] = true
		if f.Required && strings.TrimSpace(values[f.Name]) == "" {
			problems = append(problems, config.FieldError{Field: "fields." + f.Name, Message: "is required"})
		}
	}
	for name := range values {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	slices.Sort(unknown)
	for _, name := range unknown {
		problems = append(problems, config.FieldError{Field: "fields." + name, Message: "is not a field of this form"})
	}
	return problems
}

// consumeState spends the state and checks it was issued for adapter and the
// tenant still assigns adapter to the same kind.
func (s *Service) consumeState(ctx context.Context, adapter, state string) (tenant, kind string, err error) {
	if state == "" {
		return "", "", fmt.Errorf("oauth state missing: %w", ErrUnauthorized)
	}
	tenant, stateAdapter, kind, err := s.store.ConsumeOAuthState(ctx, hashState(state), s.now())
	if errors.Is(err, ErrNotFound) {
		return "", "", fmt.Errorf("oauth state unknown, used or expired: %w", ErrUnauthorized)
	}
	if err != nil {
		return "", "", err
	}
	if stateAdapter != adapter {
		return "", "", fmt.Errorf("oauth state of %s used for %s: %w", stateAdapter, adapter, ErrUnauthorized)
	}
	t, err := s.store.GetTenant(ctx, tenant)
	if err != nil {
		return "", "", err
	}
	if kindOf(t, adapter) != kind {
		return "", "", fmt.Errorf("adapter %s no longer assigned to tenant %s: %w", adapter, tenant, ErrUnauthorized)
	}
	return tenant, kind, nil
}

// switchTracker saves a tracker connection, replacing one to another
// workspace atomically. A workspace other than the last one connected (even
// if that connection was deleted) is refused while the tenant has live
// projects: their tickets belong to the old workspace.
func (s *Service) switchTracker(ctx context.Context, c Connection, cred SealedCredential) (Connection, error) {
	last, err := s.store.LastTrackerExternalID(ctx, c.TenantSlug)
	if err != nil {
		return Connection{}, err
	}
	if last != "" && last != c.ExternalID {
		if err := s.requireNoProjects(ctx, c.TenantSlug); err != nil {
			return Connection{}, err
		}
	}
	// ponytail: the replaced credential is not revoked; revoking first would break the old
	// connection if the save fails, and the provider call cannot join the transaction.
	return s.store.ReplaceTrackerConnection(ctx, c.TenantSlug, c, cred)
}

// requireNoProjects is ErrProjectsExist while the tenant has live projects.
func (s *Service) requireNoProjects(ctx context.Context, tenant string) error {
	projects, err := s.store.ListProjects(ctx, tenant)
	if err != nil {
		return err
	}
	if len(projects) > 0 {
		return fmt.Errorf("tenant %s has %d projects on its tracker workspace: %w", tenant, len(projects), ErrProjectsExist)
	}
	return nil
}

func (s *Service) ListConnections(ctx context.Context, tenant string) ([]Connection, error) {
	if err := s.connectionsReady(); err != nil {
		return nil, err
	}
	if err := s.requireTenant(ctx, tenant); err != nil {
		return nil, err
	}
	return s.store.ListConnections(ctx, tenant)
}

func (s *Service) GetConnection(ctx context.Context, tenant string, id uuid.UUID) (Connection, error) {
	if err := s.connectionsReady(); err != nil {
		return Connection{}, err
	}
	if err := s.requireTenant(ctx, tenant); err != nil {
		return Connection{}, err
	}
	return s.store.GetConnection(ctx, tenant, id)
}

// DeleteConnection asks the adapter to revoke the credential (best effort,
// failures are logged) and soft-deletes the connection. A tracker connection
// stays while the tenant has projects.
func (s *Service) DeleteConnection(ctx context.Context, tenant string, id uuid.UUID) error {
	c, err := s.GetConnection(ctx, tenant, id)
	if err != nil {
		return err
	}
	if c.Kind == KindTracker {
		if err := s.requireNoProjects(ctx, tenant); err != nil {
			return err
		}
	}
	if err := s.disconnect(ctx, c); err != nil {
		s.log.Warn("disconnect at adapter failed; deleting anyway", "connection", c.ID, "adapter", c.Adapter, "error", err)
	}
	if err := s.store.DeleteConnection(ctx, tenant, id); err != nil {
		return err
	}
	s.changed(ctx)
	return nil
}

func (s *Service) disconnect(ctx context.Context, c Connection) error {
	plain, err := s.openCredential(ctx, c)
	if err != nil {
		return err
	}
	return s.connector.Disconnect(ctx, c.Adapter, c.Kind, plain)
}

// openCredential decrypts the stored credential of c.
func (s *Service) openCredential(ctx context.Context, c Connection) ([]byte, error) {
	sealed, err := s.store.ConnectionCredential(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	plain, err := s.box.Open(sealed.KeyID, sealed.Data)
	if err != nil {
		return nil, fmt.Errorf("connection %s of tenant %s: %w", c.ID, c.TenantSlug, err)
	}
	return plain, nil
}
