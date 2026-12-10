package web

import (
	"net/http"
	"strings"
	"testing"
)

// The multi-project dashboard guards (R2-2a-3, part of #33).
//
// The fixture is the keyset one: Org A owns api and web, Org B owns billing and
// exists only to be unreachable. A project card renders its key inside
// <span class="mono">, so the guards assert on that markup instead of on a bare
// word that copy could also contain.

const (
	cardAPI     = "<span class=\"mono\">api</span>"
	cardWeb     = "<span class=\"mono\">web</span>"
	cardBilling = "<span class=\"mono\">billing</span>"
)

// Guard 1: the landing page carries both of the org's projects and neither the
// foreign project's card nor its defects.
func TestMultiProjectDashboardAggregates(t *testing.T) {
	fx := openMultiServer(t)
	for _, path := range []string{"/", "/?project=all"} {
		code, body := fx.do(t, "viewer-a@example.com", path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, code)
			continue
		}
		for _, want := range []string{cardAPI, cardWeb, "api exploded", "web exploded"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", path, want)
			}
		}
		if strings.Contains(body, cardBilling) || strings.Contains(body, "billing exploded") {
			t.Errorf("%s: leaks the foreign org", path)
		}
	}
}

// Guard 2: a named project narrows the page, a foreign one is not found.
func TestMultiProjectDashboardNarrows(t *testing.T) {
	fx := openMultiServer(t)
	code, body := fx.do(t, "viewer-a@example.com", "/?project=api")
	if code != http.StatusOK {
		t.Fatalf("api: status %d", code)
	}
	// The narrowed page renders one focal card, not the card strip, so the
	// project is proven by its own defect and by the absence of the others.
	if !strings.Contains(body, "api exploded") {
		t.Errorf("api page is missing its own defect")
	}
	for _, leak := range []string{cardWeb, cardBilling, "web exploded"} {
		if strings.Contains(body, leak) {
			t.Errorf("api page leaks %q", leak)
		}
	}
	if code, _ := fx.do(t, "viewer-a@example.com", "/?project=billing"); code != http.StatusNotFound {
		t.Errorf("foreign project: status %d, want 404", code)
	}
}

// Guard 3: an org-scoped share landing reads the whole set; a project-scoped one
// stays on its project.
func TestMultiProjectDashboardShareLanding(t *testing.T) {
	fx := openMultiServer(t)
	code, body := fx.do(t, "", "/share/"+fx.tokenOrg)
	if code != http.StatusOK {
		t.Fatalf("org link: status %d", code)
	}
	for _, want := range []string{cardAPI, cardWeb} {
		if !strings.Contains(body, want) {
			t.Errorf("org link is missing %q", want)
		}
	}
	if strings.Contains(body, cardBilling) {
		t.Errorf("org link leaks the foreign org")
	}
	apiPath := "/share/" + fx.tokenAPI
	for _, path := range []string{apiPath, apiPath + "?project=all"} {
		code, body := fx.do(t, "", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		if !strings.Contains(body, "api exploded") {
			t.Errorf("%s: project-scoped link is missing its own project", path)
		}
		if strings.Contains(body, cardWeb) || strings.Contains(body, "web exploded") {
			t.Errorf("%s: project-scoped link escaped its project", path)
		}
	}
	if code, _ := fx.do(t, "", apiPath+"?project=web"); code != http.StatusNotFound {
		t.Errorf("project link asked for web: status %d, want 404", code)
	}
}
