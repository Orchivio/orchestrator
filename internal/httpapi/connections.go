package httpapi

import (
	"net/http"
	"time"

	"github.com/orchivio/orchestrator/internal/admin"
)

// connectionDTO never carries the credential or the webhook secret.
type connectionDTO struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`
	Adapter   string     `json:"adapter"`
	Label     string     `json:"label"`
	Status    string     `json:"status"`
	CreatedAt time.Time  `json:"createdAt"`
	Webhook   webhookDTO `json:"webhook"`
}

type webhookDTO struct {
	Configured     bool       `json:"configured"`
	LastReceivedAt *time.Time `json:"lastReceivedAt"`
}

func connectionOut(c admin.Connection) connectionDTO {
	return connectionDTO{c.ID.String(), c.Kind, c.Adapter, c.Label, c.Status, c.CreatedAt,
		webhookDTO{c.WebhookConfigured, c.WebhookLastReceivedAt}}
}

// enableWebhook answers the only response that ever carries the secret.
func (a *adminAPI) enableWebhook(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	u, secret, err := a.svc.EnableWebhook(r.Context(), r.PathValue("slug"), id)
	if err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	a.send(w, http.StatusOK, 0, map[string]string{"url": u, "secret": secret})
}

func (a *adminAPI) disableWebhook(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		a.noContent(w, a.svc.DisableWebhook(r.Context(), r.PathValue("slug"), id))
	}
}

func (a *adminAPI) authorize(w http.ResponseWriter, r *http.Request) {
	u, err := a.svc.Authorize(r.Context(), r.PathValue("slug"), r.PathValue("adapter"))
	if err != nil {
		a.fail(w, err)
		return
	}
	a.send(w, http.StatusOK, 0, map[string]string{"url": u})
}

func (a *adminAPI) listConnections(w http.ResponseWriter, r *http.Request) {
	items, err := a.svc.ListConnections(r.Context(), r.PathValue("slug"))
	list(a, w, items, err, connectionOut)
}

func (a *adminAPI) getConnection(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	c, err := a.svc.GetConnection(r.Context(), r.PathValue("slug"), id)
	if err != nil {
		a.fail(w, err)
		return
	}
	a.send(w, http.StatusOK, 0, connectionOut(c))
}

func (a *adminAPI) deleteConnection(w http.ResponseWriter, r *http.Request) {
	if id, ok := pathID(w, r); ok {
		a.noContent(w, a.svc.DeleteConnection(r.Context(), r.PathValue("slug"), id))
	}
}

type formFieldDTO struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Secret   bool   `json:"secret"`
	Required bool   `json:"required"`
}

func (a *adminAPI) connectForm(w http.ResponseWriter, r *http.Request) {
	fields, err := a.svc.ConnectForm(r.Context(), r.PathValue("slug"), r.PathValue("adapter"))
	if err != nil {
		a.fail(w, err)
		return
	}
	out := make([]formFieldDTO, len(fields))
	for i, f := range fields {
		out[i] = formFieldDTO{f.Name, f.Label, f.Secret, f.Required}
	}
	a.send(w, http.StatusOK, 0, map[string]any{"fields": out})
}

func (a *adminAPI) formConnect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Fields map[string]string `json:"fields"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	slug := r.PathValue("slug")
	c, created, err := a.svc.FormConnect(r.Context(), slug, r.PathValue("adapter"), req.Fields)
	if err != nil {
		a.fail(w, err)
		return
	}
	if created {
		a.created(w, "/tenants/"+slug+"/connections/"+c.ID.String(), 0, connectionOut(c))
		return
	}
	a.send(w, http.StatusOK, 0, connectionOut(c))
}
