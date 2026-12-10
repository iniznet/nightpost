package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// #44: an org that owns zero projects can still be CONFIGURED. A brand-new
// client org starts with no projects, and creating the first one happens on a
// configure page, so those pages must reach the org before any project exists.
// Telemetry pages keep the sealed empty state.

func openZeroProjectServer(t *testing.T) *multiFixture {
	t.Helper()
	fx := openMultiServer(t)
	org, err := fx.st.CreateOrg("Fresh Client", "fresh-client")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	if _, err := fx.st.CreateOrgUser("fresh-owner@example.com", "owner-password", org, store.RoleOwner); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if _, err := fx.st.CreateOrgUser("fresh-viewer@example.com", "viewer-password", org, store.RoleViewer); err != nil {
		t.Fatalf("viewer: %v", err)
	}
	fx.cookies["fresh-owner@example.com"] = loginCookie(t, fx.srv.URL, "fresh-owner@example.com", "owner-password")
	fx.cookies["fresh-viewer@example.com"] = loginCookie(t, fx.srv.URL, "fresh-viewer@example.com", "viewer-password")
	return fx
}

// foreignStrings are what the other two orgs in the fixture own. A configure
// page reached by the empty org must carry none of them.
const sealedDocMarker = "<title>No projects yet · Nightpost</title>"

var foreignStrings = []string{"client-a", "client-b", "billing", "viewer-a@example.com", "viewer-b@example.com", "owner-a@example.com"}

// Guard 1: the four configure pages answer 200 to the owner of a zero-project
// org, and the page carries no other tenant's data.
func TestZeroProjectOrgOwnerCanConfigure(t *testing.T) {
	fx := openZeroProjectServer(t)
	for _, path := range []string{"/orgs", "/keys", "/alerts", "/digest"} {
		code, body := fx.do(t, "fresh-owner@example.com", path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, code)
			continue
		}
		// The configure templates carry their own "No projects yet — create one"
		// empty LIST state, so the sealed document is identified by its title.
		if strings.Contains(body, sealedDocMarker) {
			t.Errorf("%s still answered the sealed empty state", path)
		}
		for _, foreign := range foreignStrings {
			if strings.Contains(body, foreign) {
				t.Errorf("%s leaked %q from another org", path, foreign)
			}
		}
	}
}

// Guard 2: the first project is created from that state, and it lands in the
// caller's own org.
func TestZeroProjectOrgOwnerCreatesFirstProject(t *testing.T) {
	fx := openZeroProjectServer(t)
	// The handler answers 200 with the page that carries the minted key, so the
	// operator can copy it before it scrolls away; it is not a redirect.
	code, created := fx.post(t, "fresh-owner@example.com", "/keys/create", url.Values{"project": {"fresh-app"}})
	if code != http.StatusOK || !strings.Contains(created, "fresh-app") {
		t.Fatalf("create: status %d, body does not name the new project", code)
	}
	code, body := fx.do(t, "fresh-owner@example.com", "/keys")
	if code != http.StatusOK || !strings.Contains(body, "fresh-app") {
		t.Fatalf("the new project is not on the keys page: status %d", code)
	}
	// The other orgs still cannot see it.
	if _, other := fx.do(t, "viewer-b@example.com", "/keys"); strings.Contains(other, "fresh-app") {
		t.Error("Org B sees the project Org Fresh created")
	}
}

// Guard 3: a viewer of the empty org is refused on every configure page.
func TestZeroProjectOrgViewerIsRefused(t *testing.T) {
	fx := openZeroProjectServer(t)
	for _, path := range []string{"/orgs", "/keys", "/alerts"} {
		if code, _ := fx.do(t, "fresh-viewer@example.com", path); code != http.StatusForbidden {
			t.Errorf("%s as viewer: status %d, want 403", path, code)
		}
	}
	// The digest is a report a viewer may read; only its settings are a write.
	code, digest := fx.do(t, "fresh-viewer@example.com", "/digest")
	if code != http.StatusOK || strings.Contains(digest, sealedDocMarker) {
		t.Errorf("/digest as viewer: status %d, sealed %v", code, strings.Contains(digest, sealedDocMarker))
	}
	for _, foreign := range foreignStrings {
		if strings.Contains(digest, foreign) {
			t.Errorf("/digest leaked %q", foreign)
		}
	}
	if code, _ := fx.post(t, "fresh-viewer@example.com", "/keys/create", url.Values{"project": {"nope"}}); code != http.StatusForbidden {
		t.Errorf("viewer create: status %d, want 403", code)
	}
}

// Guard 4: the telemetry seal is unchanged — every telemetry page still answers
// the empty state, not the configure view.
func TestZeroProjectOrgTelemetryStillSealed(t *testing.T) {
	fx := openZeroProjectServer(t)
	for _, path := range []string{"/", "/errors", "/issues", "/logs", "/performance", "/performance/routes", "/releases", "/jobs", "/queries"} {
		code, body := fx.do(t, "fresh-owner@example.com", path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want the sealed 200", path, code)
		}
		if !strings.Contains(body, sealedDocMarker) {
			t.Errorf("%s no longer renders the sealed empty state", path)
		}
	}
}
