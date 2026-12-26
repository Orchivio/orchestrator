package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"

	pluginv1 "github.com/orchivio/orchestrator/contract/gen/orchivio/plugin/v1"
	"github.com/orchivio/orchestrator/internal/admin"
)

// Header names that never reach an adapter; authorization only on the
// app-wide way, where adapters verify it themselves (Jira Cloud's JWT).
const (
	authorizationHeader      = "authorization"
	proxyAuthorizationHeader = "proxy-authorization"
)

type hooks struct {
	svc      *admin.Service
	tracker  func(ctx context.Context, tenant string, ev *pluginv1.TrackerEvent) error
	codeHost func(ctx context.Context, tenant string, ev *pluginv1.CodeHostEvent) error
	log      *slog.Logger
}

// NewHooks serves POST /hooks/{adapter}/{connectionId} and the app-wide
// POST /hooks/{adapter}. No API token: the adapter checks the signature. The
// events go to tracker or codeHost (the stream handlers, which drop
// duplicates). Responses carry no body: 204 handled or ignored, 401 bad
// signature, 404 unknown connection or way the adapter does not support, 413
// body over 1 MiB.
func NewHooks(svc *admin.Service, tracker func(ctx context.Context, tenant string, ev *pluginv1.TrackerEvent) error,
	codeHost func(ctx context.Context, tenant string, ev *pluginv1.CodeHostEvent) error, log *slog.Logger) http.Handler {
	h := &hooks{svc: svc, tracker: tracker, codeHost: codeHost, log: log}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /hooks/{adapter}/{id}", h.connection)
	mux.HandleFunc("POST /hooks/{adapter}", h.appWide)
	return mux
}

func (h *hooks) connection(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil || id == uuid.Nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	d, ok := delivery(w, r, false)
	if !ok {
		return
	}
	evs, err := h.svc.ReceiveWebhook(r.Context(), r.PathValue("adapter"), id, d)
	h.finish(w, r, evs, err)
}

func (h *hooks) appWide(w http.ResponseWriter, r *http.Request) {
	d, ok := delivery(w, r, true)
	if !ok {
		return
	}
	evs, err := h.svc.ReceiveAppWebhook(r.Context(), r.PathValue("adapter"), d)
	h.finish(w, r, evs, err)
}

// delivery reads the request for the adapter; false means it already answered.
func delivery(w http.ResponseWriter, r *http.Request, keepAuthorization bool) (admin.WebhookDelivery, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return admin.WebhookDelivery{}, false
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
		return admin.WebhookDelivery{}, false
	}
	headers := make(map[string]string, len(r.Header))
	for name, values := range r.Header {
		name = strings.ToLower(name)
		if name != proxyAuthorizationHeader && (keepAuthorization || name != authorizationHeader) {
			headers[name] = strings.Join(values, ", ")
		}
	}
	return admin.WebhookDelivery{Headers: headers, Body: body, QueryToken: r.URL.Query().Get("token")}, true
}

// finish routes the events and answers. Routing errors are logged like
// stream errors and not retried: polling does not re-pick an event whose
// routing failed after MarkInbound ran, as it is a duplicate by then.
// Refusals anyone on the internet can provoke (401, 404) log at Debug only.
func (h *hooks) finish(w http.ResponseWriter, r *http.Request, evs admin.WebhookEvents, err error) {
	if err != nil {
		status := hookStatus(err)
		level := slog.LevelWarn
		if status == http.StatusUnauthorized || status == http.StatusNotFound {
			level = slog.LevelDebug
		}
		h.log.Log(r.Context(), level, "webhook refused", "adapter", r.PathValue("adapter"), "connection", r.PathValue("id"), "status", status, "error", err)
		w.WriteHeader(status)
		return
	}
	// detached: a provider hanging up must not abort half-routed events
	ctx := context.WithoutCancel(r.Context())
	for _, ev := range evs.Tracker {
		if err := h.tracker(ctx, evs.Tenant, ev); err != nil {
			h.log.Error("handle webhook event", "kind", "tracker", "tenant", evs.Tenant, "external_id", ev.GetExternalId(), "error", err)
		}
	}
	for _, ev := range evs.CodeHost {
		if err := h.codeHost(ctx, evs.Tenant, ev); err != nil {
			h.log.Error("handle webhook event", "kind", "codehost", "tenant", evs.Tenant, "external_id", ev.GetExternalId(), "error", err)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func hookStatus(err error) int {
	var rejected *admin.RejectedError
	switch {
	case errors.Is(err, admin.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, admin.ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.As(err, &rejected):
		return http.StatusBadRequest
	case errors.Is(err, admin.ErrUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, admin.ErrAdapter), errors.Is(err, admin.ErrNotConnected):
		return http.StatusBadGateway
	}
	return http.StatusInternalServerError
}
