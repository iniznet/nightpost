package web

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// S4 guards. Every one fails red if its invariant breaks.

var shareSeq int64

// seedShare mints a link straight into the store: the read guards do not need
// the management form, only the row.
func seedShare(t *testing.T, fx *tenancyFixture, orgID int64, project, label string, expiresAt int64) (int64, string) {
	t.Helper()
	token := fmt.Sprintf("sharetoken-%d-%d", time.Now().UnixNano(), atomic.AddInt64(&shareSeq, 1))
	id, err := fx.st.CreateShareLink(orgID, project, label, shareTokenHash(token), "owner-a@example.com", expiresAt)
	if err != nil {
		t.Fatalf("seed share link: %v", err)
	}
	return id, token
}

// anonGet is the whole point of guard 1: no cookie at all.
func anonGet(t *testing.T, fx *tenancyFixture, path string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, fx.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("request %s: %v", path, err)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func anonDo(t *testing.T, fx *tenancyFixture, method, path string) int {
	t.Helper()
	req, err := http.NewRequest(method, fx.srv.URL+path, nil)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func noLeak(t *testing.T, where, body string, forbidden ...string) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(body, s) {
			t.Errorf("%s leaked %q", where, s)
		}
	}
}

// Guard 1.
func TestShareLinkReadsWithoutASession(t *testing.T) {
	fx := openTenancyServer(t)
	_, token := seedShare(t, fx, fx.ids.orgA, "", "Client A review", 0)
	base := "/share/" + token

	for _, path := range []string{"", "/issues", fmt.Sprintf("/issues/%d", fx.ids.issueA),
		"/performance", "/performance/routes", "/jobs", "/releases", "/digest"} {
		resp, body := anonGet(t, fx, base+path)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", base+path, resp.StatusCode)
		}
		if !strings.Contains(body, "Client A") {
			t.Errorf("GET %s did not render its own org", base+path)
		}
		noLeak(t, "GET "+path, body, "Client B", "proj-b")
	}
}

// Guard 2.
func TestShareLinkProjectScopeNarrows(t *testing.T) {
	fx := openTenancyServer(t)
	if err := fx.st.EnsureProject("proj-a2"); err != nil {
		t.Fatalf("project a2: %v", err)
	}
	if err := fx.st.AssignProjectToOrg("proj-a2", fx.ids.orgA); err != nil {
		t.Fatalf("assign a2: %v", err)
	}
	issueA2, err := fx.st.RecordError("proj-a2", "AppError", "A2 exploded", "fp-a2", "production", "error", nil)
	if err != nil {
		t.Fatalf("issue a2: %v", err)
	}

	_, token := seedShare(t, fx, fx.ids.orgA, "proj-a", "A1 only", 0)
	base := "/share/" + token

	for _, path := range []string{fmt.Sprintf("/issues/%d", issueA2),
		"/issues?" + url.Values{"project": {"proj-a2"}}.Encode(),
		"/?" + url.Values{"project": {"proj-a2"}}.Encode()} {
		if code := anonDo(t, fx, http.MethodGet, base+path); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	if _, body := anonGet(t, fx, base+"/issues"); strings.Contains(body, "proj-a2") {
		t.Error("a project-scoped token listed its sibling project")
	}
}

// Guard 3.
func TestShareLinkForeignIDs404(t *testing.T) {
	fx := openTenancyServer(t)
	_, token := seedShare(t, fx, fx.ids.orgA, "", "A review", 0)
	base := "/share/" + token

	for _, path := range []string{
		fmt.Sprintf("/issues/%d", fx.ids.issueB),
		fmt.Sprintf("/performance/routes/%d", fx.ids.routeB),
		"/performance/requests/" + fx.ids.traceB,
		"/jobs/queue/nightly?" + url.Values{"project": {"proj-b"}}.Encode(),
	} {
		if code := anonDo(t, fx, http.MethodGet, base+path); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
}

// Guard 4.
func TestShareLinkRevokedAndExpired404(t *testing.T) {
	fx := openTenancyServer(t)

	id, token := seedShare(t, fx, fx.ids.orgA, "", "revoked soon", 0)
	if code := anonDo(t, fx, http.MethodGet, "/share/"+token); code != http.StatusOK {
		t.Fatalf("live link = %d, want 200", code)
	}
	if err := fx.st.RevokeShareLink(fx.ids.orgA, id, time.Now().Unix()); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if code := anonDo(t, fx, http.MethodGet, "/share/"+token); code != http.StatusNotFound {
		t.Errorf("revoked link = %d, want 404", code)
	}

	_, expired := seedShare(t, fx, fx.ids.orgA, "", "expired", time.Now().Add(-time.Minute).Unix())
	if code := anonDo(t, fx, http.MethodGet, "/share/"+expired); code != http.StatusNotFound {
		t.Errorf("expired link = %d, want 404", code)
	}
}

// Guard 5.
func TestShareLinkSurfaceAndMethodLockdown(t *testing.T) {
	fx := openTenancyServer(t)
	_, token := seedShare(t, fx, fx.ids.orgA, "", "surface", 0)
	base := "/share/" + token

	for _, path := range []string{"/logs", "/keys", "/orgs", "/settings", "/alerts"} {
		if code := anonDo(t, fx, http.MethodGet, base+path); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if code := anonDo(t, fx, method, base+"/issues"); code != http.StatusMethodNotAllowed {
			t.Errorf("%s /issues = %d, want 405", method, code)
		}
	}
}

// Guard 6.
func TestShareLinkHeadersAndNoTokenLeak(t *testing.T) {
	fx := openTenancyServer(t)

	code, created := fx.do(t, "owner-a", http.MethodPost, "/orgs/shares/create", url.Values{
		"org": {"client-a"}, "label": {"Weekly review"}, "ttl_days": {"7"},
	})
	if code != http.StatusOK {
		t.Fatalf("create = %d, want 200", code)
	}
	match := regexp.MustCompile("/share/([A-Za-z0-9_-]{16,})").FindStringSubmatch(created)
	if match == nil {
		t.Fatalf("create response carried no share URL:\n%s", truncForTest(created))
	}
	token := match[1]

	// Shown once, in this response, and nowhere else.
	// The URL renders as an href and as its own text: one response, not one
	// substring. The next response must not carry it at all.
	if !strings.Contains(created, token) {
		t.Error("the create response must show the token once")
	}
	_, orgs := fx.do(t, "owner-a", http.MethodGet, "/orgs", nil)
	if strings.Contains(orgs, token) {
		t.Error("GET /orgs must never render the token again")
	}

	// The store keeps a hash, not the token: a lookup by token fails and a
	// lookup by hash succeeds, which is the behavioural proof.
	if _, err := fx.st.ShareLinkByHash(token); err == nil {
		t.Error("the raw token must not resolve as a hash")
	}
	if _, err := fx.st.ShareLinkByHash(shareTokenHash(token)); err != nil {
		t.Errorf("the hash must resolve: %v", err)
	}
	if actions, err := fx.st.AdminActions(10); err == nil {
		for _, a := range actions {
			if strings.Contains(a.Detail, token) || strings.Contains(a.Target, token) {
				t.Error("the audit line must not carry the token")
			}
		}
	}

	// Headers on a page and on a refusal alike.
	base := "/share/" + token
	for _, path := range []string{"", "/logs", "/nope"} {
		resp, _ := anonGet(t, fx, base+path)
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s Cache-Control = %q", path, got)
		}
		if got := resp.Header.Get("Referrer-Policy"); got != "no-referrer" {
			t.Errorf("%s Referrer-Policy = %q", path, got)
		}
		if got := resp.Header.Get("X-Robots-Tag"); got != "noindex, nofollow" {
			t.Errorf("%s X-Robots-Tag = %q", path, got)
		}
	}
}

func truncForTest(s string) string {
	if len(s) > 400 {
		return s[:400]
	}
	return s
}

// Guard 7.
func TestShareManagementTenancy(t *testing.T) {
	fx := openTenancyServer(t)

	form := url.Values{"org": {"client-a"}, "label": {"minted"}, "ttl_days": {"30"}}
	// A viewer of this org is refused for its role (403). A viewer of another
	// org is refused as a tenancy probe (404), the same answer a foreign id gets.
	for user, want := range map[string]int{"viewer-a": http.StatusForbidden, "viewer-b": http.StatusNotFound} {
		if code, _ := fx.do(t, user, http.MethodPost, "/orgs/shares/create", form); code != want {
			t.Errorf("%s create = %d, want %d", user, code, want)
		}
	}

	// A foreign project cannot be named, and neither can a foreign org.
	foreignProject := url.Values{"org": {"client-a"}, "label": {"x"}, "project_key": {"proj-b"}}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/orgs/shares/create", foreignProject); code != http.StatusNotFound {
		t.Errorf("create for a foreign project = %d, want 404", code)
	}
	foreignOrg := url.Values{"org": {"client-b"}, "label": {"x"}}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/orgs/shares/create", foreignOrg); code != http.StatusNotFound {
		t.Errorf("create for a foreign org = %d, want 404", code)
	}

	// A link owned by another org cannot be revoked.
	bID, _ := seedShare(t, fx, fx.ids.orgB, "", "B link", 0)
	revoke := url.Values{"org": {"client-a"}, "id": {fmt.Sprintf("%d", bID)}}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/orgs/shares/revoke", revoke); code != http.StatusNotFound {
		t.Errorf("revoke of a foreign link = %d, want 404", code)
	}
	if code, _ := fx.do(t, "viewer-a", http.MethodPost, "/orgs/shares/revoke", revoke); code != http.StatusForbidden {
		t.Errorf("viewer revoke = %d, want 403", code)
	}

	// The owner's own create still works, and its link is live.
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/orgs/shares/create", form); code != http.StatusOK {
		t.Errorf("owner create = %d, want 200", code)
	}
	links, err := fx.st.ListShareLinks(fx.ids.orgA)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(links) != 1 || !links[0].Active() {
		t.Errorf("owner link not stored active: %+v", links)
	}
}

var _ = store.RoleViewer
