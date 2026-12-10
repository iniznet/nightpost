package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// The multi-project keyset guards (R2-2a-2, part of #33).
//
// Org A owns two projects (api, web); Org B owns one (billing) and exists only
// to be unreachable. A merged list must carry both of A's projects, never B's
// rows, and must page without duplicates across the whole set.

type multiFixture struct {
	srv      *httptest.Server
	st       *store.Store
	cookies  map[string]string
	orgA     int64
	orgB     int64
	tokenOrg string
	tokenAPI string
}

func openMultiServer(t *testing.T) *multiFixture {
	t.Helper()
	st := openKeysStore(t)
	hash, err := store.HashPassword("super-password")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if _, err := st.CreateUserIfNone("super@example.com", hash); err != nil {
		t.Fatalf("admin: %v", err)
	}
	orgA, err := st.CreateOrg("Client A", "client-a")
	if err != nil {
		t.Fatalf("org a: %v", err)
	}
	orgB, err := st.CreateOrg("Client B", "client-b")
	if err != nil {
		t.Fatalf("org b: %v", err)
	}
	for _, p := range []struct {
		key string
		org int64
	}{{"api", orgA}, {"web", orgA}, {"billing", orgB}} {
		if err := st.EnsureProject(p.key); err != nil {
			t.Fatalf("project %s: %v", p.key, err)
		}
		if err := st.AssignProjectToOrg(p.key, p.org); err != nil {
			t.Fatalf("assign %s: %v", p.key, err)
		}
	}
	for email, org := range map[string]int64{"viewer-a@example.com": orgA, "viewer-b@example.com": orgB} {
		if _, err := st.CreateOrgUser(email, "viewer-password", org, store.RoleViewer); err != nil {
			t.Fatalf("user %s: %v", email, err)
		}
	}
	// Recorded five times each so the pain order puts them on the first page: the
	// seeded rows below are one-offs and would otherwise fill it.
	for _, e := range []struct {
		key, class, msg, fp string
	}{{"api", "ApiError", "api exploded", "fp-api"}, {"web", "WebError", "web exploded", "fp-web"}, {"billing", "BillingError", "billing exploded", "fp-bill"}} {
		for n := 0; n < 5; n++ {
			if _, err := st.RecordError(e.key, e.class, e.msg, e.fp, "production", "error", nil); err != nil {
				t.Fatalf("%s error: %v", e.key, err)
			}
		}
	}
	for _, p := range []string{"api", "web", "billing"} {
		if _, err := st.RecordLog(p, "worker", "error", p+" log line", nil, "production"); err != nil {
			t.Fatalf("log %s: %v", p, err)
		}
	}
	// 60 extra issues spread over both of A's projects so the merged list needs
	// a second page.
	for i := 0; i < 60; i++ {
		key := "api"
		if i%2 == 1 {
			key = "web"
		}
		if _, err := st.RecordError(key, "Seed", fmt.Sprintf("seed %d", i), "fp-seed-"+strconv.Itoa(i), "production", "error", nil); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}
	auth := NewAuth(st, []byte("multi-test-secret-000000000000"))
	mux := http.NewServeMux()
	Register(mux, st, nil, auth)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fx := &multiFixture{srv: srv, st: st, orgA: orgA, orgB: orgB, cookies: map[string]string{}}
	for _, email := range []string{"viewer-a@example.com", "viewer-b@example.com"} {
		fx.cookies[email] = loginCookie(t, srv.URL, email, "viewer-password")
	}
	expires := time.Now().Add(24 * time.Hour).Unix()
	fx.tokenOrg = "org-scoped-token-0000000000000000"
	if _, err := st.CreateShareLink(orgA, "", "org", shareTokenHash(fx.tokenOrg), "owner-a@example.com", expires); err != nil {
		t.Fatalf("org link: %v", err)
	}
	fx.tokenAPI = "api-scoped-token-00000000000000000"
	if _, err := st.CreateShareLink(orgA, "api", "api", shareTokenHash(fx.tokenAPI), "owner-a@example.com", expires); err != nil {
		t.Fatalf("api link: %v", err)
	}
	return fx
}

// do drives a request as one signed-in account, or anonymously with a share
// token path.
func (f *multiFixture) do(t *testing.T, email, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, f.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if email != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.cookies[email]})
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// Guard 1: the org's whole set renders on all three screens, with and without
// the explicit all-projects value, and never the foreign org.
func TestMultiProjectKeysetAggregates(t *testing.T) {
	fx := openMultiServer(t)
	cases := []struct {
		path  string
		own   []string
		label string
	}{
		{"/errors", []string{"api exploded", "web exploded"}, "exploded"},
		{"/issues?type=error", []string{"api exploded", "web exploded"}, "exploded"},
		{"/logs", []string{"api log line", "web log line"}, "log line"},
	}
	for _, c := range cases {
		for _, set := range []string{"", "all"} {
			sep := "?"
			if strings.Contains(c.path, "?") {
				sep = "&"
			}
			path := c.path
			if set != "" {
				path += sep + "project=all"
			}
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
			if strings.Contains(body, "billing "+c.label) {
				t.Errorf("%s: leaks the foreign org", path)
			}
		}
	}
}

// Guard 2: the merged cursor pages over both projects with no duplicate and no
// skipped row.
func TestMultiProjectKeysetPaginates(t *testing.T) {
	fx := openMultiServer(t)
	code, first := fx.do(t, "viewer-a@example.com", "/errors")
	if code != http.StatusOK {
		t.Fatalf("/errors: status %d", code)
	}
	if strings.Contains(first, "billing exploded") {
		t.Fatalf("first page leaks the foreign org")
	}
	link := regexp.MustCompile("href=\"(/errors[^\"]*before=[^\"]*)\"").FindStringSubmatch(first)
	if link == nil {
		t.Fatalf("first page carries no next link")
	}
	second, body := fx.do(t, "viewer-a@example.com", strings.ReplaceAll(link[1], "&amp;", "&"))
	if second != http.StatusOK {
		t.Fatalf("page 2: status %d", second)
	}
	if strings.Contains(body, "billing exploded") {
		t.Fatalf("page 2 leaks the foreign org")
	}
	seed := regexp.MustCompile("seed (\\d+)")
	seen := map[string]bool{}
	dupes := 0
	for _, page := range []string{first, body} {
		for _, m := range seed.FindAllStringSubmatch(page, -1) {
			if seen[m[1]] {
				dupes++
			}
			seen[m[1]] = true
		}
	}
	if len(seen) != 60 {
		t.Errorf("saw %d distinct seeded issues across two pages, want 60", len(seen))
	}
	if dupes != 0 {
		t.Errorf("%d seeded issues appeared on both pages", dupes)
	}
}

// Guard 3: a named project narrows strictly, and a foreign one is not found.
func TestMultiProjectNarrowsAndHidesForeign(t *testing.T) {
	fx := openMultiServer(t)
	code, body := fx.do(t, "viewer-a@example.com", "/errors?project=api")
	if code != http.StatusOK {
		t.Fatalf("api: status %d", code)
	}
	if !strings.Contains(body, "api exploded") {
		t.Errorf("api page is missing its own row")
	}
	for _, leak := range []string{"web exploded", "billing exploded"} {
		if strings.Contains(body, leak) {
			t.Errorf("api page leaks %q", leak)
		}
	}
	if code, _ := fx.do(t, "viewer-a@example.com", "/errors?project=billing"); code != http.StatusNotFound {
		t.Errorf("foreign project: status %d, want 404", code)
	}
}

// Guard 4: an org-scoped share link reads the whole set; a project-scoped link
// stays on its project even when asked for another, and logs stay closed.
func TestMultiProjectShareLinks(t *testing.T) {
	fx := openMultiServer(t)
	code, body := fx.do(t, "", "/share/"+fx.tokenOrg+"/issues")
	if code != http.StatusOK {
		t.Fatalf("org link: status %d", code)
	}
	for _, want := range []string{"api exploded", "web exploded"} {
		if !strings.Contains(body, want) {
			t.Errorf("org link is missing %q", want)
		}
	}
	if strings.Contains(body, "billing exploded") {
		t.Errorf("org link leaks the foreign org")
	}

	apiPath := "/share/" + fx.tokenAPI + "/issues"
	for _, path := range []string{apiPath, apiPath + "?project=all"} {
		code, body := fx.do(t, "", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		if !strings.Contains(body, "api exploded") || strings.Contains(body, "web exploded") {
			t.Errorf("%s: project-scoped link escaped its project", path)
		}
	}
	if code, _ := fx.do(t, "", apiPath+"?project=web"); code != http.StatusNotFound {
		t.Errorf("project link asked for web: status %d, want 404", code)
	}
	if code, _ := fx.do(t, "", "/share/"+fx.tokenAPI+"/logs"); code != http.StatusNotFound {
		t.Errorf("share logs: status %d, want 404", code)
	}
}
