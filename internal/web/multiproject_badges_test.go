package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// The multi-project row guards (R2-2b, closes #33).
//
// The fixture is the keyset one: Org A owns api and web, Org B owns billing.
// A set page badges every row with its project; a single-project org keeps
// today's markup, which is why the goldens do not move.

// Guard 1: every migrated list names the project its rows belong to, and never
// names the foreign org.
func TestMultiProjectRowsCarryTheProject(t *testing.T) {
	fx := openMultiServer(t)
	seedLeaderboards(t, fx)
	seedMultiPerformance(t, fx)
	for _, path := range []string{
		"/errors", "/issues", "/jobs", "/queries", "/releases", "/performance/routes",
	} {
		code, body := fx.do(t, "viewer-a@example.com", path)
		if code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", path, code)
			continue
		}
		for _, want := range []string{`class="chip">api</span>`, `class="chip">web</span>`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing project badge %s", path, want)
			}
		}
		if strings.Contains(body, "billing") {
			t.Errorf("%s: leaks the foreign org", path)
		}
	}
}

// Guard 2: a single-project org renders no badge, so its HTML stays byte
// identical to the page the slice started from.
func TestSingleProjectRowsKeepTheirMarkup(t *testing.T) {
	fx := openMultiServer(t)
	seedLeaderboards(t, fx)
	for _, path := range []string{"/errors", "/jobs", "/releases"} {
		code, body := fx.do(t, "viewer-b@example.com", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		if strings.Contains(body, `class="chip">billing`) {
			t.Errorf("%s: a single-project org rendered a project badge", path)
		}
		if !strings.Contains(body, "billing") {
			t.Errorf("%s: org B lost its own row", path)
		}
	}
}

// Guard 3: a project-scoped link whose project left the org reads Orphaned on
// /orgs, stays revocable, and is still refused at use.
func TestOrphanedShareLinkIsNamed(t *testing.T) {
	fx := openMultiServer(t)
	if _, err := fx.st.CreateOrgUser("owner-a@example.com", "owner-password", fx.orgA, store.RoleOwner); err != nil {
		t.Fatalf("owner a: %v", err)
	}
	fx.cookies["owner-a@example.com"] = loginCookie(t, fx.srv.URL, "owner-a@example.com", "owner-password")

	// The link is pinned to api while api is still in Org A.
	code, body := fx.do(t, "owner-a@example.com", "/orgs?org=client-a")
	if code != http.StatusOK {
		t.Fatalf("orgs before the move: status %d", code)
	}
	if strings.Contains(body, "Orphaned") {
		t.Fatal("a live project-scoped link read Orphaned before its project moved")
	}

	// api moves to Org B: the link's scope no longer exists in Org A.
	if err := fx.st.AssignProjectToOrg("api", fx.orgB); err != nil {
		t.Fatalf("move api: %v", err)
	}

	code, body = fx.do(t, "owner-a@example.com", "/orgs?org=client-a")
	if code != http.StatusOK {
		t.Fatalf("orgs after the move: status %d", code)
	}
	if !strings.Contains(body, "Orphaned") {
		t.Error("the orphaned link is still drawn as active")
	}
	if !strings.Contains(body, "api") {
		t.Error("the orphaned link lost its scope cell")
	}
	if !strings.Contains(body, "/orgs/shares/revoke") {
		t.Error("the orphaned link has no revoke control")
	}
	// The org-scoped link survives, so the page still offers a working share.
	if code, _ := fx.do(t, "", "/share/"+fx.tokenOrg+"/jobs"); code != http.StatusOK {
		t.Errorf("the org-scoped link broke after an unrelated move: status %d", code)
	}
	// The orphaned link is refused at use, not merely labelled.
	if code, _ := fx.do(t, "", "/share/"+fx.tokenAPI+"/jobs"); code != http.StatusNotFound {
		t.Errorf("the orphaned link answered %d, want 404", code)
	}
}
