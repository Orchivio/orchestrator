package config

import "testing"

func validProject() (Tenant, Project) {
	return Tenant{Profiles: map[string]Profile{"default": {}}},
		Project{Name: "demo", TrackerKey: "ORC", Profile: "default"}
}

func fieldsOf(errs []FieldError) []string {
	out := make([]string, len(errs))
	for i, e := range errs {
		out[i] = e.Field
	}
	return out
}

func TestStatusMapRejectsUnknownState(t *testing.T) {
	tn, p := validProject()
	p.StatusMap = map[string]string{"done": "Done"}
	if got := fieldsOf(ValidateProject(tn, p)); len(got) != 1 || got[0] != "statusMap.done" {
		t.Fatalf("fields = %v", got)
	}
}

func TestStatusMapRejectsEmptyValue(t *testing.T) {
	tn, p := validProject()
	p.StatusMap = map[string]string{"running": ""}
	if got := fieldsOf(ValidateProject(tn, p)); len(got) != 1 || got[0] != "statusMap.running" {
		t.Fatalf("fields = %v", got)
	}
}

func TestStatusMapRejectsWhitespaceValue(t *testing.T) {
	tn, p := validProject()
	p.StatusMap = map[string]string{"running": " \t"}
	if got := fieldsOf(ValidateProject(tn, p)); len(got) != 1 || got[0] != "statusMap.running" {
		t.Fatalf("fields = %v", got)
	}
}

func TestStatusMapAcceptsRunStates(t *testing.T) {
	tn, p := validProject()
	p.StatusMap = map[string]string{"running": "In Progress", "waiting_for_input": "Blocked", "pushing": "In Progress",
		"succeeded": "In Review", "failed": "Open", "cancelled": "Open"}
	if errs := ValidateProject(tn, p); len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
}

func TestReviewTriggerValues(t *testing.T) {
	tn, p := validProject()
	p.ReviewTrigger = TriggerAny
	if errs := ValidateProject(tn, p); len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
	p.ReviewTrigger = "always"
	if got := fieldsOf(ValidateProject(tn, p)); len(got) != 1 || got[0] != "reviewTrigger" {
		t.Fatalf("fields = %v", got)
	}
}

func TestEffectiveReviewTriggerDefaultsToMention(t *testing.T) {
	if got := (Project{}).EffectiveReviewTrigger(); got != TriggerMention {
		t.Fatalf("got %q", got)
	}
	if got := (Project{ReviewTrigger: TriggerAny}).EffectiveReviewTrigger(); got != TriggerAny {
		t.Fatalf("got %q", got)
	}
}

func TestRoleEntryForms(t *testing.T) {
	for _, ok := range []string{"a@b.de", "jira:jdoe", "jira:id:5b10ac8d82e05b22cc7d4ef5"} {
		tn, p := validProject()
		p.Roles = Roles{Questions: []string{ok}, Tasks: []string{ok}}
		if errs := ValidateProject(tn, p); len(errs) != 0 {
			t.Errorf("%q rejected: %v", ok, errs)
		}
	}
	for _, bad := range []string{"JIRA:x", "jdoe"} {
		tn, p := validProject()
		p.Roles = Roles{Questions: []string{bad}, Tasks: []string{"a@b.de", bad}}
		got := fieldsOf(ValidateProject(tn, p))
		if len(got) != 2 || got[0] != "roles.questions[0]" || got[1] != "roles.tasks[1]" {
			t.Errorf("%q: fields = %v", bad, got)
		}
	}
}

func TestCommentTriggerAcceptsMention(t *testing.T) {
	tn, p := validProject()
	p.CommentTrigger = TriggerMention
	if errs := ValidateProject(tn, p); len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}
}

func TestCommentTriggerRejectsUnknownValue(t *testing.T) {
	tn, p := validProject()
	p.CommentTrigger = "always"
	if got := fieldsOf(ValidateProject(tn, p)); len(got) != 1 || got[0] != "commentTrigger" {
		t.Fatalf("fields = %v", got)
	}
}

func TestEffectiveCommentTriggerDefaultsToAny(t *testing.T) {
	if got := (Project{}).EffectiveCommentTrigger(); got != TriggerAny {
		t.Fatalf("default = %q", got)
	}
}

func TestSandboxEgressRoutesValidation(t *testing.T) {
	okRoute := Route{Name: "nexus", URL: "https://nexus.example.com"}
	cases := []struct {
		name   string
		mutate func(p *Project)
		want   []string
	}{
		{"image and catalogEntry", func(p *Project) { p.Sandbox = Sandbox{Image: "a/b:1", CatalogEntry: "x"} }, []string{"sandbox"}},
		{"bad image", func(p *Project) { p.Sandbox.Image = "UPPER CASE" }, []string{"sandbox.image"}},
		{"duplicate egress", func(p *Project) { p.Egress = []string{"a:443", "a:443"} }, []string{"egress[1]"}},
		{"bad egress", func(p *Project) { p.Egress = []string{"nope"} }, []string{"egress[0]"}},
		{"reserved egress", func(p *Project) { p.Egress = []string{"Orchivio-proxy-r1:8090"} }, []string{"egress[0]"}},
		{"route url with query", func(p *Project) { p.Routes = []Route{{Name: "nexus", URL: okRoute.URL + "/?a=1"}} }, []string{"routes[0].url"}},
		{"route url with fragment", func(p *Project) { p.Routes = []Route{{Name: "nexus", URL: okRoute.URL + "/#f"}} }, []string{"routes[0].url"}},
		{"bad route name", func(p *Project) { p.Routes = []Route{{Name: "Nexus", URL: okRoute.URL}} }, []string{"routes[0].name"}},
		{"duplicate route name", func(p *Project) { p.Routes = []Route{okRoute, okRoute} }, []string{"routes[1].name"}},
		{"http url", func(p *Project) { p.Routes = []Route{{Name: "nexus", URL: "http://x"}} }, []string{"routes[0].url"}},
		{"credentials in url", func(p *Project) { p.Routes = []Route{{Name: "nexus", URL: "https://user:pw@nexus.example.com/"}} }, []string{"routes[0].url"}},
		{"basic without username", func(p *Project) {
			p.Routes = []Route{{Name: "nexus", URL: okRoute.URL, Auth: &RouteAuth{Type: AuthBasic}}}
		}, []string{"routes[0].auth.username"}},
		{"header without headerName", func(p *Project) {
			p.Routes = []Route{{Name: "nexus", URL: okRoute.URL, Auth: &RouteAuth{Type: AuthHeader}}}
		}, []string{"routes[0].auth.headerName"}},
		{"unknown auth type", func(p *Project) {
			p.Routes = []Route{{Name: "nexus", URL: okRoute.URL, Auth: &RouteAuth{Type: "digest"}}}
		}, []string{"routes[0].auth.type"}},
		{"all valid", func(p *Project) {
			p.Sandbox = Sandbox{CatalogEntry: "java"}
			p.Egress = []string{"repo.example.com:443"}
			p.Routes = []Route{{Name: "nexus", URL: okRoute.URL, Auth: &RouteAuth{Type: AuthBasic, Username: "u"}}, {Name: "b", URL: okRoute.URL, Auth: &RouteAuth{Type: AuthBearer}}}
		}, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tn, p := validProject()
			c.mutate(&p)
			got := fieldsOf(ValidateProject(tn, p))
			if len(got) != len(c.want) || (len(got) > 0 && got[0] != c.want[0]) {
				t.Fatalf("fields = %v, want %v", got, c.want)
			}
		})
	}
}
