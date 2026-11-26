package admin_test

import (
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/orchivio/orchestrator/internal/admin"
	"github.com/orchivio/orchestrator/internal/catalog"
	"github.com/orchivio/orchestrator/internal/config"
)

type fakeCatalog map[string]catalog.Entry

func (f fakeCatalog) Lookup(id string) (catalog.Entry, bool) { e, ok := f[id]; return e, ok }

func routeProject(profileID uuid.UUID, secret string) admin.Project {
	return admin.Project{TenantSlug: "acme", Name: "Res", TrackerKey: "RES", ProfileID: profileID,
		Routes: []admin.Route{{Name: "nexus", URL: "https://nexus.example.com",
			Auth: &admin.RouteAuth{Type: config.AuthBasic, Username: "u", Secret: secret}}}}
}

// newRouteEnv is a connection env whose tenant acme is connected to its tracker.
func newRouteEnv(t *testing.T) *connEnv {
	t.Helper()
	e := newConnEnv(t)
	connectDirectly(t, e.store, e.box, "acme", admin.KindTracker, "linear", "ws-acme")
	return e
}

func requireField(t *testing.T, err error, field, msg string) {
	t.Helper()
	var ve *admin.ValidationError
	if !errors.As(err, &ve) || fieldMessage(ve, field) != msg {
		t.Fatalf("want %s: %q, got err = %v", field, msg, err)
	}
}

func TestCreateProjectSealsRouteSecret(t *testing.T) {
	e := newRouteEnv(t)
	created, err := e.svc.CreateProject(ctx, routeProject(e.store.profileID(), "s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	stored := e.store.projects[created.ID].Routes[0].Auth
	if stored.Secret != "" || stored.Sealed == nil {
		t.Fatalf("stored auth = %+v", stored)
	}
	plain, err := e.box.Open(stored.Sealed.KeyID, stored.Sealed.Data)
	if err != nil || string(plain) != "s3cret" {
		t.Fatalf("open = %q, %v", plain, err)
	}
}

func TestCreateProjectDiscardsClientSealed(t *testing.T) {
	e := newRouteEnv(t)
	p := routeProject(e.store.profileID(), "")
	p.Routes[0].Auth.Sealed = &admin.SealedSecret{KeyID: e.box.KeyID(), Data: []byte("forged")}
	_, err := e.svc.CreateProject(ctx, p)
	requireField(t, err, "routes[0].auth.secret", "required")
}

func TestUpdateProjectKeepsSecretWithoutNewOne(t *testing.T) {
	e := newRouteEnv(t)
	created, err := e.svc.CreateProject(ctx, routeProject(e.store.profileID(), "s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.GetProject(ctx, "acme", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := e.svc.UpdateProject(ctx, got, 0)
	if err != nil {
		t.Fatal(err)
	}
	before, after := created.Routes[0].Auth.Sealed, updated.Routes[0].Auth.Sealed
	if after == nil || after.KeyID != before.KeyID || string(after.Data) != string(before.Data) {
		t.Fatalf("sealed changed: %+v -> %+v", before, after)
	}
}

func TestUpdateProjectRequiresSecretWhenURLChanges(t *testing.T) {
	e := newRouteEnv(t)
	created, err := e.svc.CreateProject(ctx, routeProject(e.store.profileID(), "s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	p := e.store.projects[created.ID]
	p.Routes = []admin.Route{{Name: "nexus", URL: "https://evil.example.com", Auth: p.Routes[0].Auth}}
	_, err = e.svc.UpdateProject(ctx, p, 0)
	requireField(t, err, "routes[0].auth.secret", "required when url changes")
	if e.store.projects[created.ID].Version != 1 {
		t.Fatal("store updated")
	}
}

func TestCreateProjectRejectsAuthWithoutSecret(t *testing.T) {
	e := newRouteEnv(t)
	_, err := e.svc.CreateProject(ctx, routeProject(e.store.profileID(), ""))
	requireField(t, err, "routes[0].auth.secret", "required")
}

func TestCreateProjectRejectsSecretWithoutBox(t *testing.T) {
	st := newMemStore()
	svc := admin.NewService(st, map[string]string{"linear": "l", "github": "g"}, nil, nil, "", time.Now, uuid.New,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	prof := seed(t, svc)
	_, err := svc.CreateProject(ctx, routeProject(prof.ID, "s3cret"))
	requireField(t, err, "routes[0].auth.secret", "secret storage not configured (ORCHIVIO_SECRET_KEY)")
}

func TestCreateProjectRejectsUnknownCatalogEntry(t *testing.T) {
	for name, cat := range map[string]admin.CatalogLookup{"no catalog": nil, "missing": fakeCatalog{"java": {ID: "java"}}} {
		t.Run(name, func(t *testing.T) {
			e := newRouteEnv(t)
			if cat != nil {
				e.svc.UseCatalog(cat)
			}
			p := admin.Project{TenantSlug: "acme", Name: "Res", TrackerKey: "RES", ProfileID: e.store.profileID(),
				Sandbox: config.Sandbox{CatalogEntry: "x"}}
			_, err := e.svc.CreateProject(ctx, p)
			requireField(t, err, "sandbox.catalogEntry", `unknown catalog entry "x"`)
		})
	}
}

func TestCreateProjectAcceptsKnownCatalogEntry(t *testing.T) {
	e := newRouteEnv(t)
	e.svc.UseCatalog(fakeCatalog{"java": {ID: "java"}})
	p := admin.Project{TenantSlug: "acme", Name: "Res", TrackerKey: "RES", ProfileID: e.store.profileID(),
		Sandbox: config.Sandbox{CatalogEntry: "java"}, Egress: []string{"repo.example.com:443"}}
	created, err := e.svc.CreateProject(ctx, p)
	if err != nil || created.Sandbox.CatalogEntry != "java" || created.Egress[0] != "repo.example.com:443" {
		t.Fatalf("created = %+v, err = %v", created, err)
	}
}

func TestLoadOpensRouteSecrets(t *testing.T) {
	e := newRouteEnv(t)
	p := routeProject(e.store.profileID(), "s3cret")
	p.Routes = append(p.Routes, admin.Route{Name: "broken", URL: "https://b.example.com",
		Auth: &admin.RouteAuth{Type: config.AuthBearer, Secret: "other-secret"}})
	created, err := e.svc.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	e.store.projects[created.ID].Routes[1].Auth.Sealed.KeyID = "unknown-key"
	cfg, err := e.svc.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, cp, _ := cfg.ProjectFor("acme", "RES")
	if len(cp.Routes) != 1 || cp.Routes[0].Name != "nexus" || cp.Routes[0].Auth.Secret != "s3cret" {
		t.Fatalf("routes = %+v", cp.Routes)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, created.ID.String()) || !strings.Contains(logs, "route=broken") || strings.Contains(logs, "other-secret") {
		t.Fatalf("logs = %s", logs)
	}
}
