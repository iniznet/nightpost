package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// The multi-project leaderboard guards (R2-2a-4, part of #33).
//
// The fixture is the keyset one: Org A owns api and web, Org B owns billing. Each
// seed names its project so a merged table proves both projects and a leak proves
// the tenant bound.

func seedLeaderboards(t *testing.T, fx *multiFixture) {
	t.Helper()
	for _, p := range []string{"api", "web", "billing"} {
		if _, err := fx.st.RecordQuery(p, "SELECT * FROM "+p+"_table", 30, "pgsql", "production"); err != nil {
			t.Fatalf("query %s: %v", p, err)
		}
		if err := fx.st.RecordJob(p, "queue", p+"_nightly", "default", 1, true, 1, ""); err != nil {
			t.Fatalf("job %s: %v", p, err)
		}
		// /releases reads the session table, not the release table: a release
		// row without a session beacon never reaches the page.
		if err := fx.st.UpsertSession(store.Session{
			ProjectKey: p, Release: "v-" + p + "-1", SessionID: "s-" + p, Status: "ok",
		}); err != nil {
			t.Fatalf("session %s: %v", p, err)
		}
	}
}

// Guard 1: all three screens carry both of the org's projects and never the
// foreign one, in set mode and in the default mode.
func TestMultiProjectLeaderboardsAggregate(t *testing.T) {
	fx := openMultiServer(t)
	seedLeaderboards(t, fx)
	cases := []struct {
		path string
		own  []string
	}{
		{"/queries", []string{"api_table", "web_table"}},
		{"/jobs", []string{"api_nightly", "web_nightly"}},
		{"/releases", []string{"v-api-1", "v-web-1"}},
	}
	for _, c := range cases {
		for _, suffix := range []string{"", "?project=all"} {
			path := c.path + suffix
			code, body := fx.do(t, "viewer-a@example.com", path)
			if code != http.StatusOK {
				t.Errorf("%s: status %d, want 200", path, code)
				continue
			}
			for _, want := range c.own {
				if !strings.Contains(body, want) {
					t.Errorf("%s: missing %q from the caller's own set", path, want)
				}
			}
			for _, foreign := range []string{"billing_table", "billing_nightly", "v-billing-1"} {
				if strings.Contains(body, foreign) {
					t.Errorf("%s: leaks %q", path, foreign)
				}
			}
		}
	}
}

// Guard 2: a named project narrows, a foreign one is not found.
func TestMultiProjectLeaderboardsNarrow(t *testing.T) {
	fx := openMultiServer(t)
	seedLeaderboards(t, fx)
	for _, c := range []struct{ path, own, other string }{
		{"/queries?project=api", "api_table", "web_table"},
		{"/jobs?project=api", "api_nightly", "web_nightly"},
	} {
		code, body := fx.do(t, "viewer-a@example.com", c.path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", c.path, code)
		}
		if !strings.Contains(body, c.own) || strings.Contains(body, c.other) || strings.Contains(body, "billing_") {
			t.Errorf("%s: did not narrow to the named project", c.path)
		}
	}
	for _, path := range []string{"/queries?project=billing", "/jobs?project=billing", "/releases?project=billing"} {
		if code, _ := fx.do(t, "viewer-a@example.com", path); code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, code)
		}
	}
}

// Guard 3: an org-scoped share link reads both projects; a project-scoped link
// stays pinned.
func TestMultiProjectLeaderboardsShare(t *testing.T) {
	fx := openMultiServer(t)
	seedLeaderboards(t, fx)
	code, body := fx.do(t, "", "/share/"+fx.tokenOrg+"/jobs")
	if code != http.StatusOK {
		t.Fatalf("org link jobs: status %d", code)
	}
	for _, want := range []string{"api_nightly", "web_nightly"} {
		if !strings.Contains(body, want) {
			t.Errorf("org link is missing %q", want)
		}
	}
	if strings.Contains(body, "billing_nightly") {
		t.Errorf("org link leaks the foreign org")
	}
	apiPath := "/share/" + fx.tokenAPI + "/jobs"
	if code, body := fx.do(t, "", apiPath); code != http.StatusOK || !strings.Contains(body, "api_nightly") || strings.Contains(body, "web_nightly") {
		t.Errorf("project link escaped its project (status %d)", code)
	}
	if code, _ := fx.do(t, "", apiPath+"?project=web"); code != http.StatusNotFound {
		t.Errorf("project link asked for web: status %d, want 404", code)
	}
}
