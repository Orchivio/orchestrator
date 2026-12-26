package config

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
)

var (
	roleSystemPattern = regexp.MustCompile(`^[a-z]+:.+$`)
	roleEmailPattern  = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
)
var (
	imagePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:@-]*$`) // ponytail: not the full OCI grammar
	routeNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// reservedHostPrefix names Orchivio's own containers (proxies, runs); no
// project may allow egress to them.
const reservedHostPrefix = "orchivio-"

var trackerKeyPattern = regexp.MustCompile(`^[A-Z][A-Z0-9]{0,9}$`)

// FieldError names the invalid field (JSON path notation) and why.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// DefaultMilestones lists all milestones; the caller fills empty projects with it.
func DefaultMilestones() []string {
	return []string{MilestoneStarted, MilestoneQuestion, MilestoneClassifier, MilestoneResult}
}

// ValidateProject checks a project against its tenant. Tracker-key uniqueness
// is the database's job.
func ValidateProject(t Tenant, p Project) []FieldError {
	var errs []FieldError
	add := func(field, format string, args ...any) {
		errs = append(errs, FieldError{field, fmt.Sprintf(format, args...)})
	}
	if p.Name == "" {
		add("name", "required")
	}
	if p.TrackerKey == "" {
		add("trackerKey", "required")
	} else if !trackerKeyPattern.MatchString(p.TrackerKey) {
		add("trackerKey", "must be uppercase letters and digits, starting with a letter")
	}
	if _, ok := t.Profiles[p.Profile]; !ok {
		add("profile", "unknown profile %q", p.Profile)
	}
	inRepos := func(slug string) bool {
		return slices.ContainsFunc(p.Repos, func(r Repo) bool { return r.Slug == slug })
	}
	if d := p.Classifier.DefaultRepo; d != "" && !inRepos(d) {
		add("classifier.defaultRepo", "%q is not in repos", d)
	}
	labels := make([]string, 0, len(p.Classifier.RepoLabels))
	for label := range p.Classifier.RepoLabels {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	for _, label := range labels {
		if slug := p.Classifier.RepoLabels[label]; !inRepos(slug) {
			add("classifier.repoLabels."+label, "%q is not in repos", slug)
		}
	}
	known := DefaultMilestones()
	for i, m := range p.Milestones {
		if !slices.Contains(known, m) {
			add(fmt.Sprintf("milestones[%d]", i), "unknown milestone %q", m)
		}
	}
	validateStatusMap(p, add)
	if rt := p.EffectiveReviewTrigger(); rt != TriggerMention && rt != TriggerAny {
		add("reviewTrigger", "must be %q or %q", TriggerMention, TriggerAny)
	}
	if ct := p.EffectiveCommentTrigger(); ct != TriggerMention && ct != TriggerAny {
		add("commentTrigger", "must be %q or %q", TriggerMention, TriggerAny)
	}
	for _, list := range []struct {
		field   string
		entries []string
	}{{"roles.questions", p.Roles.Questions}, {"roles.tasks", p.Roles.Tasks}} {
		for i, e := range list.entries {
			if !roleEmailPattern.MatchString(e) && !roleSystemPattern.MatchString(e) {
				add(fmt.Sprintf("%s[%d]", list.field, i), "%q is neither an e-mail address nor <system>:<username> or <system>:id:<id>", e)
			}
		}
	}
	validateSandbox(p.Sandbox, add)
	validateEgress(p.Egress, add)
	validateRoutes(p.Routes, add)
	return errs
}

type addFunc = func(field, format string, args ...any)

func validateSandbox(s Sandbox, add addFunc) {
	if s.Image != "" && s.CatalogEntry != "" {
		add("sandbox", "set either image or catalogEntry, not both")
	}
	if s.Image != "" && !ValidImageRef(s.Image) {
		add("sandbox.image", "invalid image reference %q", s.Image)
	}
}

// ValidImageRef reports whether s looks like an image reference that is safe
// to hand to podman (lowercase, no spaces, cannot be mistaken for an option).
func ValidImageRef(s string) bool {
	return imagePattern.MatchString(s)
}

func validateEgress(egress []string, add addFunc) {
	seen := map[string]bool{}
	for i, e := range egress {
		field := fmt.Sprintf("egress[%d]", i)
		switch {
		case !ValidHostPort(e):
			add(field, "%q is not host:port", e)
		case strings.HasPrefix(strings.ToLower(e), reservedHostPrefix):
			add(field, "reserved host %q", e)
		case seen[e]:
			add(field, "duplicate entry %q", e)
		}
		seen[e] = true
	}
}

func validateRoutes(routes []Route, add addFunc) {
	seen := map[string]bool{}
	for i, r := range routes {
		prefix := fmt.Sprintf("routes[%d]", i)
		switch {
		case !routeNamePattern.MatchString(r.Name):
			add(prefix+".name", "must match %s", routeNamePattern)
		case seen[r.Name]:
			add(prefix+".name", "duplicate route name %q", r.Name)
		}
		seen[r.Name] = true
		validateRouteURL(r.URL, prefix+".url", add)
		if r.Auth != nil {
			validateRouteAuth(*r.Auth, prefix+".auth", add)
		}
	}
}

func validateRouteURL(raw, field string, add addFunc) {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "":
		add(field, "must be an https URL")
	case u.User != nil:
		add(field, "must not contain credentials; use auth")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		add(field, "must not contain query or fragment")
	}
}

func validateRouteAuth(a RouteAuth, prefix string, add addFunc) {
	switch a.Type {
	case AuthBasic:
		if a.Username == "" {
			add(prefix+".username", "required for %s auth", AuthBasic)
		}
	case AuthHeader:
		if a.HeaderName == "" {
			add(prefix+".headerName", "required for %s auth", AuthHeader)
		}
	case AuthBearer:
	default:
		add(prefix+".type", "must be %q, %q or %q", AuthBasic, AuthBearer, AuthHeader)
	}
}

func validateStatusMap(p Project, add func(field, format string, args ...any)) {
	states := StatusMapStates()
	keys := make([]string, 0, len(p.StatusMap))
	for state := range p.StatusMap {
		keys = append(keys, state)
	}
	sort.Strings(keys)
	for _, state := range keys {
		status := p.StatusMap[state]
		switch {
		case !slices.Contains(states, state):
			add("statusMap."+state, "unknown state %q", state)
		case strings.TrimSpace(status) == "":
			add("statusMap."+state, "status name must not be empty")
		}
	}
}
