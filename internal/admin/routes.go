package admin

import (
	"errors"
	"fmt"

	"github.com/orchivio/orchestrator/internal/config"
)

const (
	msgSecretStorage   = "secret storage not configured (ORCHIVIO_SECRET_KEY)"
	msgSecretURLChange = "required when url changes"
)

// sealRoutes returns next with every plaintext route secret sealed. A route
// without a new secret keeps the sealed one of the current route of the same
// name, but only while its URL is unchanged, so a stored secret is never sent
// to a new host. A client-sent Sealed is always discarded. The input is not modified.
func (s *Service) sealRoutes(cur, next []Route) ([]Route, []config.FieldError, error) {
	sealed := map[string]Route{}
	for _, r := range cur {
		if r.Auth != nil && r.Auth.Sealed != nil {
			sealed[r.Name] = r
		}
	}
	out := make([]Route, len(next))
	var errs []config.FieldError
	for i, r := range next {
		out[i] = r
		if r.Auth == nil {
			continue
		}
		auth, msg, err := s.sealAuth(*r.Auth, r.URL, sealed[r.Name])
		if err != nil {
			return nil, nil, fmt.Errorf("seal secret of route %s: %w", r.Name, err)
		}
		if msg != "" {
			errs = append(errs, config.FieldError{Field: fmt.Sprintf("routes[%d].auth.secret", i), Message: msg})
		}
		out[i].Auth = &auth
	}
	return out, errs, nil
}

// sealAuth seals a's secret, or takes the one of prev (zero: none); msg names a validation failure.
func (s *Service) sealAuth(a RouteAuth, url string, prev Route) (RouteAuth, string, error) {
	a.Sealed = nil
	switch {
	case a.Secret != "" && s.box == nil:
		return a, msgSecretStorage, nil
	case a.Secret != "":
		data, err := s.box.Seal([]byte(a.Secret))
		if err != nil {
			return a, "", err
		}
		a.Secret, a.Sealed = "", &SealedSecret{KeyID: s.box.KeyID(), Data: data}
	case prev.Auth == nil:
		return a, msgRequired, nil
	case prev.URL != url:
		return a, msgSecretURLChange, nil
	default:
		a.Sealed = prev.Auth.Sealed
	}
	return a, "", nil
}

// validateCatalogEntry fails unless the sandbox's catalog entry, if any, exists.
func (s *Service) validateCatalogEntry(sb config.Sandbox) []config.FieldError {
	if sb.CatalogEntry == "" {
		return nil
	}
	if s.catalog != nil {
		if _, ok := s.catalog.Lookup(sb.CatalogEntry); ok {
			return nil
		}
	}
	return []config.FieldError{{Field: "sandbox.catalogEntry", Message: "unknown catalog entry " + quote(sb.CatalogEntry)}}
}

// configRoutes maps routes to the runtime config without their secrets.
func configRoutes(routes []Route) []config.Route {
	if routes == nil {
		return nil
	}
	out := make([]config.Route, len(routes))
	for i, r := range routes {
		out[i] = config.Route{Name: r.Name, URL: r.URL}
		if r.Auth != nil {
			out[i].Auth = &config.RouteAuth{Type: r.Auth.Type, Username: r.Auth.Username, HeaderName: r.Auth.HeaderName}
		}
	}
	return out
}

// openRoutes maps p's routes to the runtime config with their secrets opened.
// A route whose secret cannot be opened is logged (without the secret) and left out.
func (s *Service) openRoutes(p Project) []config.Route {
	routes := configRoutes(p.Routes)
	out := routes[:0]
	for i, r := range routes {
		if sealed := p.Routes[i].Auth; sealed != nil {
			plain, err := s.openSecret(sealed.Sealed)
			if err != nil {
				s.log.Error("route secret unusable", "tenant", p.TenantSlug, "project", p.ID, "route", r.Name, "error", err)
				continue
			}
			r.Auth.Secret = string(plain)
		}
		out = append(out, r)
	}
	return out
}

var errNoSealedSecret = errors.New("no secret storage or no sealed secret")

func (s *Service) openSecret(sealed *SealedSecret) ([]byte, error) {
	if s.box == nil || sealed == nil {
		return nil, errNoSealedSecret
	}
	return s.box.Open(sealed.KeyID, sealed.Data)
}
