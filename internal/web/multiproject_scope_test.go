package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// The multi-project scope guards (R2-2a-1, part of #33).
//
// Two invariants, both fail-closed:
//   1. an org that owns no projects renders an empty page, never an unfiltered
//      one — the legacy queries read project == "" as "every tenant";
//   2. a project key the caller does not own answers 404 on every screen, so a
//      probe cannot learn whether a foreign key exists.
//
// Every screen is exercised, including /releases and /jobs, whose scope arrives
// through f.projectFilter() rather than a direct toolbar read.

// screens is the full set one org can reach. A new screen must be added here.
var screens = []string{
	"/", "/errors", "/issues", "/logs",
	"/performance", "/performance/routes", "/releases", "/jobs", "/queries",
}

// foreignMarkers appear only in Client B's rows: B's error message and a span
// name. Seeing either on Client C's page means the query lost its tenant.
var foreignMarkers = []string{"B exploded", "GET /beta"}

// openZeroProjectOrg creates Client C, which owns no projects, and signs in as
// its viewer. This is the live leak: keys[0] does not exist, so the resolver
// leaves the project empty and the legacy SQL drops its tenant predicate.
func openZeroProjectOrg(t *testing.T, fx *tenancyFixture) {
	t.Helper()
	orgC, err := fx.st.CreateOrg("Client C", "client-c")
	if err != nil {
		t.Fatalf("org c: %v", err)
	}
	if _, err := fx.st.CreateOrgUser("viewer-c@example.com", "viewer-password", orgC, store.RoleViewer); err != nil {
		t.Fatalf("viewer c: %v", err)
	}
	fx.cookies["viewer-c"] = loginCookie(t, fx.srv.URL, "viewer-c@example.com", "viewer-password")
}

// Guard 3: a zero-project org sees an empty page on every screen, never
// another tenant's rows.
func TestZeroProjectOrgSeesNothing(t *testing.T) {
	fx := openTenancyServer(t)
	openZeroProjectOrg(t, fx)

	for _, path := range screens {
		code, body := fx.do(t, "viewer-c", http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, code)
			continue
		}
		for _, marker := range foreignMarkers {
			if strings.Contains(body, marker) {
				t.Errorf("%s: leaks %q from another org", path, marker)
			}
		}
	}
}

// Guard 2: a foreign project key answers 404 on every screen.
func TestForeignProjectKeyIsNotFound(t *testing.T) {
	fx := openTenancyServer(t)

	for _, path := range screens {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		code, _ := fx.do(t, "viewer-a", http.MethodGet, path+sep+"project=proj-b", nil)
		if code != http.StatusNotFound {
			t.Errorf("%s?project=proj-b: status %d, want 404", path, code)
		}
	}
}
