package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// The tenancy guards. Each test drives the real mux behind the real gate, so a
// missing check in a handler fails here rather than in production.
//
// Two accounts per client: an owner that may triage and a viewer that must not.
// Client B exists only to be unreachable: every foreign id in these tests belongs
// to it, and the expected answer is 404 (never 403, which would confirm it).

type tenancyIDs struct {
	orgA, orgB               int64
	issueA, issueB           int64
	profileA, profileB       int64
	routeA, routeB           int64
	traceA, traceB           string
	traceBAlpha, traceBAlpha2 string
	viewerA, viewerB, ownerA int64
}

type tenancyFixture struct {
	srv     *httptest.Server
	st      *store.Store
	cookies map[string]string
	ids     tenancyIDs
}

func openTenancyServer(t *testing.T) *tenancyFixture {
	t.Helper()
	st := openKeysStore(t)

	hash, err := store.HashPassword("super-password")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	if _, err := st.CreateUserIfNone("super@example.com", hash); err != nil {
		t.Fatalf("first admin: %v", err)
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
	}{{"proj-a", orgA}, {"proj-b", orgB}} {
		if err := st.EnsureProject(p.key); err != nil {
			t.Fatalf("project %s: %v", p.key, err)
		}
		if err := st.AssignProjectToOrg(p.key, p.org); err != nil {
			t.Fatalf("assign %s: %v", p.key, err)
		}
	}
	viewerA, err := st.CreateOrgUser("viewer-a@example.com", "viewer-password", orgA, store.RoleViewer)
	if err != nil {
		t.Fatalf("viewer a: %v", err)
	}
	viewerB, err := st.CreateOrgUser("viewer-b@example.com", "viewer-password", orgB, store.RoleViewer)
	if err != nil {
		t.Fatalf("viewer b: %v", err)
	}
	ownerA, err := st.CreateOrgUser("owner-a@example.com", "owner-password", orgA, store.RoleOwner)
	if err != nil {
		t.Fatalf("owner a: %v", err)
	}

	ids := tenancyIDs{orgA: orgA, orgB: orgB, viewerA: viewerA, viewerB: viewerB, ownerA: ownerA}
	if ids.issueA, err = st.RecordError("proj-a", "AppError", "A exploded", "fp-a", "production", "error", nil); err != nil {
		t.Fatalf("issue a: %v", err)
	}
	if ids.issueB, err = st.RecordError("proj-b", "AppError", "B exploded", "fp-b", "production", "error", nil); err != nil {
		t.Fatalf("issue b: %v", err)
	}
	ids.traceA, ids.traceB = "trace-alpha", "trace-beta"
	if ids.profileA, err = st.RecordProfile(store.ProfileInput{ProjectKey: "proj-a", Type: store.ProfileTypeRequest,
		Name: "GET /alpha", DurationMs: 12, TraceID: ids.traceA}); err != nil {
		t.Fatalf("profile a: %v", err)
	}
	if ids.profileB, err = st.RecordProfile(store.ProfileInput{ProjectKey: "proj-b", Type: store.ProfileTypeRequest,
		Name: "GET /beta", DurationMs: 14, TraceID: ids.traceB}); err != nil {
		t.Fatalf("profile b: %v", err)
	}
	svcA, err := st.UpsertService("proj-a", "api-a", "go", "production", false)
	if err != nil {
		t.Fatalf("service a: %v", err)
	}
	svcB, err := st.UpsertService("proj-b", "api-b", "go", "production", false)
	if err != nil {
		t.Fatalf("service b: %v", err)
	}
	if ids.routeA, err = st.UpsertRoute(svcA, "GET", "/alpha", "http"); err != nil {
		t.Fatalf("route a: %v", err)
	}
	if ids.routeB, err = st.UpsertRoute(svcB, "GET", "/beta", "http"); err != nil {
		t.Fatalf("route b: %v", err)
	}
	now := time.Now()
	if err := st.InsertSpans([]store.TraceSpan{
		{TraceID: ids.traceA, SpanID: "sa1", ServiceID: svcA, RouteID: ids.routeA, Kind: "server", Name: "GET /alpha", DurationMs: 12, Status: "ok", CreatedAt: now},
		{TraceID: ids.traceB, SpanID: "sb1", ServiceID: svcB, RouteID: ids.routeB, Kind: "server", Name: "GET /beta", DurationMs: 14, Status: "ok", CreatedAt: now},
	}); err != nil {
		t.Fatalf("spans: %v", err)
	}
	if err := st.RecordJob("proj-a", "queue", "nightly", "default", 1.5, true, 1, ""); err != nil {
		t.Fatalf("job a: %v", err)
	}
	if err := st.RecordJob("proj-b", "queue", "nightly", "default", 2.5, true, 1, ""); err != nil {
		t.Fatalf("job b: %v", err)
	}

	auth := NewAuth(st, []byte("tenancy-test-secret-000000000000"))
	mux := http.NewServeMux()
	Register(mux, st, nil, auth)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	fx := &tenancyFixture{srv: srv, st: st, ids: ids, cookies: map[string]string{}}
	for email, pw := range map[string]string{
		"super":  "super-password",
		"viewer-a": "viewer-password",
		"viewer-b": "viewer-password",
		"owner-a":  "owner-password",
	} {
		fx.cookies[email] = loginCookie(t, srv.URL, email+"@example.com", pw)
	}
	return fx
}

// loginCookie signs one account in and returns its session cookie value.
func loginCookie(t *testing.T, base, email, password string) string {
	t.Helper()
	cl := noRedirect()
	form := url.Values{"email": {email}, "password": {password}}
	resp, err := cl.Post(base+"/login", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("login %s: %v", email, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login %s: status %d, want 303", email, resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			return c.Value
		}
	}
	t.Fatalf("login %s issued no session cookie", email)
	return ""
}

// do drives one request with a session cookie and returns status plus body.
func (f *tenancyFixture) do(t *testing.T, who, method, path string, form url.Values) (int, string) {
	t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req, err := http.NewRequest(method, f.srv.URL+path, body)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.cookies[who]})
	cl := noRedirect()
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rerr := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if rerr != nil {
			break
		}
	}
	return resp.StatusCode, sb.String()
}

// TestNakedIDsAreScoped is guard 2: every id-addressed route answers 404 for a
// record in a foreign org, and still answers 200 for the caller's own record.
func TestNakedIDsAreScoped(t *testing.T) {
	fx := openTenancyServer(t)
	id := fx.ids
	foreign := []string{
		"/issues/" + itoa(id.issueB),
		"/profiles/" + itoa(id.profileB),
		"/traces/" + id.traceB,
		"/performance/routes/" + itoa(id.routeB),
		"/performance/requests/" + id.traceB,
		"/performance/route?" + url.Values{"route": {"GET /beta"}, "project": {"proj-b"}}.Encode(),
		"/jobs/queue/nightly?" + url.Values{"project": {"proj-b"}}.Encode(),
	}
	for _, path := range foreign {
		code, body := fx.do(t, "viewer-a", http.MethodGet, path, nil)
		if code != http.StatusNotFound {
			t.Errorf("viewer-a GET %s = %d, want 404", path, code)
		}
		if strings.Contains(body, "B exploded") || strings.Contains(body, "proj-b") || strings.Contains(body, "GET /beta") {
			t.Errorf("viewer-a GET %s leaked a foreign record", path)
		}
	}
	own := []string{
		"/issues/" + itoa(id.issueA),
		"/profiles/" + itoa(id.profileA),
		"/traces/" + id.traceA,
		"/performance/routes/" + itoa(id.routeA),
		"/performance/requests/" + id.traceA,
		"/performance/route?" + url.Values{"route": {"GET /alpha"}, "project": {"proj-a"}}.Encode(),
		"/jobs/queue/nightly?" + url.Values{"project": {"proj-a"}}.Encode(),
	}
	for _, path := range own {
		if code, _ := fx.do(t, "viewer-a", http.MethodGet, path, nil); code != http.StatusOK {
			t.Errorf("viewer-a GET %s = %d, want 200 (the scope must not break its own data)", path, code)
		}
	}
}

// TestQueryParamsAreScoped is guard 3: a foreign org or project in the URL is a
// 404, never a filtered page that still renders the tenant's name.
func TestQueryParamsAreScoped(t *testing.T) {
	fx := openTenancyServer(t)
	paths := []string{
		"/?" + url.Values{"org": {"client-b"}}.Encode(),
		"/errors?" + url.Values{"project": {"proj-b"}}.Encode(),
		"/performance?" + url.Values{"org": {"client-b"}}.Encode(),
		"/jobs?" + url.Values{"project": {"proj-b"}}.Encode(),
		"/releases?" + url.Values{"project": {"proj-b"}}.Encode(),
		"/queries?" + url.Values{"project": {"proj-b"}}.Encode(),
		"/logs?" + url.Values{"project": {"proj-b"}}.Encode(),
	}
	for _, path := range paths {
		code, body := fx.do(t, "viewer-a", http.MethodGet, path, nil)
		if code != http.StatusNotFound {
			t.Errorf("viewer-a GET %s = %d, want 404", path, code)
		}
		if strings.Contains(body, "B exploded") || strings.Contains(body, "proj-b") || strings.Contains(body, "Client B") {
			t.Errorf("viewer-a GET %s leaked a foreign tenant string", path)
		}
	}
}

// TestViewerCannotWrite is guard 4: every mutating route answers 403 for a
// viewer, and the three configuration pages answer 403 too.
func TestViewerCannotWrite(t *testing.T) {
	fx := openTenancyServer(t)
	id := fx.ids
	posts := []struct {
		path string
		form url.Values
	}{
		{"/issues/" + itoa(id.issueA) + "/resolve", url.Values{}},
		{"/issues/" + itoa(id.issueA) + "/reopen", url.Values{}},
		{"/keys/rotate", url.Values{"project": {"proj-a"}}},
		{"/keys/revoke", url.Values{"project": {"proj-a"}}},
		{"/keys/origin", url.Values{"project": {"proj-a"}, "cors_origin": {"https://a.example"}}},
		{"/orgs/create", url.Values{"name": {"Nope"}}},
		{"/orgs/assign", url.Values{"project": {"proj-a"}, "org": {"client-a"}}},
		{"/orgs/project/purge", url.Values{"project": {"proj-a"}, "confirm": {"proj-a"}}},
		{"/orgs/project/delete", url.Values{"project": {"proj-a"}, "confirm": {"proj-a"}}},
		{"/orgs/org/delete", url.Values{"org": {"client-a"}, "confirm": {"client-a"}}},
		{"/settings/save", url.Values{"retention_days": {"7"}}},
		{"/orgs/member/create", url.Values{"org": {"client-a"}, "email": {"x@example.com"}, "password": {"long-password"}, "role": {"viewer"}}},
		{"/orgs/member/role", url.Values{"org": {"client-a"}, "user": {itoa(id.viewerA)}, "role": {"admin"}}},
		{"/orgs/member/remove", url.Values{"org": {"client-a"}, "user": {itoa(id.viewerA)}}},
		{"/orgs/user/delete", url.Values{"user": {itoa(id.viewerA)}}},
	}
	for _, p := range posts {
		if code, _ := fx.do(t, "viewer-a", http.MethodPost, p.path, p.form); code != http.StatusForbidden {
			t.Errorf("viewer-a POST %s = %d, want 403", p.path, code)
		}
	}
	for _, path := range []string{"/keys", "/orgs", "/settings"} {
		if code, _ := fx.do(t, "viewer-a", http.MethodGet, path, nil); code != http.StatusForbidden {
			t.Errorf("viewer-a GET %s = %d, want 403", path, code)
		}
	}
	// The viewer still renders its own telemetry, and renders no Configure link.
	code, body := fx.do(t, "viewer-a", http.MethodGet, "/", nil)
	if code != http.StatusOK {
		t.Fatalf("viewer-a GET / = %d, want 200", code)
	}
	if strings.Contains(body, "Configure") {
		t.Error("the viewer's nav must not offer Configure")
	}
	if !strings.Contains(body, "proj-a") {
		t.Error("the viewer's dashboard must still show its own project")
	}
}

// TestOwnerIsScopedToItsOrg is guard 5: an owner may act inside its org and
// nowhere else, and may not reach the instance settings.
func TestOwnerIsScopedToItsOrg(t *testing.T) {
	fx := openTenancyServer(t)
	id := fx.ids

	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/keys/rotate", url.Values{"project": {"proj-b"}}); code != http.StatusForbidden {
		t.Errorf("owner-a rotating client B's key = %d, want 403", code)
	}
	if key, _ := fx.st.ProjectIngestKey("proj-b"); key != "" {
		t.Error("a refused rotation must not write a key")
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/issues/"+itoa(id.issueB)+"/resolve", url.Values{}); code != http.StatusForbidden {
		t.Errorf("owner-a resolving client B's issue = %d, want 403", code)
	}
	if issue, _ := fx.st.Issue(id.issueB); issue.Resolved {
		t.Error("a refused resolve must not change the issue")
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/orgs/member/create",
		url.Values{"org": {"client-b"}, "email": {"new@example.com"}, "password": {"long-password"}, "role": {"viewer"}}); code != http.StatusForbidden {
		t.Errorf("owner-a adding a member to client B = %d, want 403", code)
	}
	if code, _ := fx.do(t, "owner-a", http.MethodGet, "/settings", nil); code != http.StatusForbidden {
		t.Errorf("owner-a GET /settings = %d, want 403", code)
	}

	// Its own org stays fully usable.
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/keys/rotate", url.Values{"project": {"proj-a"}}); code != http.StatusOK {
		t.Errorf("owner-a rotating its own key = %d, want 200", code)
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/issues/"+itoa(id.issueA)+"/resolve", url.Values{}); code != http.StatusSeeOther {
		t.Errorf("owner-a resolving its own issue = %d, want 303", code)
	}
	code, body := fx.do(t, "owner-a", http.MethodGet, "/orgs", nil)
	if code != http.StatusOK {
		t.Fatalf("owner-a GET /orgs = %d, want 200", code)
	}
	if !strings.Contains(body, "Client A") || strings.Contains(body, "Client B") {
		t.Error("the org page must list the owner's org and no other")
	}
}

// TestRevocationIsImmediate is guard 6 at the HTTP layer: the stateless cookie
// stops working on the next request, not at expiry.
func TestRevocationIsImmediate(t *testing.T) {
	fx := openTenancyServer(t)

	if code, _ := fx.do(t, "viewer-b", http.MethodGet, "/", nil); code != http.StatusOK {
		t.Fatalf("viewer-b before removal = %d, want 200", code)
	}
	if err := fx.st.RemoveOrgMember(fx.ids.orgB, fx.ids.viewerB); err != nil {
		t.Fatalf("remove membership: %v", err)
	}
	if code, _ := fx.do(t, "viewer-b", http.MethodGet, "/", nil); code != http.StatusFound {
		t.Errorf("viewer-b after removal = %d, want 302 to /login", code)
	}

	// A downgrade from admin to viewer must kill the cookie minted as admin.
	adminID, err := fx.st.CreateOrgUser("admin-a@example.com", "admin-password", fx.ids.orgA, store.RoleAdmin)
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	fx.cookies["admin"] = loginCookie(t, fx.srv.URL, "admin-a@example.com", "admin-password")
	if code, _ := fx.do(t, "admin", http.MethodPost, "/keys/rotate", url.Values{"project": {"proj-a"}}); code != http.StatusOK {
		t.Fatalf("admin-a rotating its own key = %d, want 200", code)
	}
	if err := fx.st.UpdateOrgMemberRole(fx.ids.orgA, adminID, store.RoleViewer); err != nil {
		t.Fatalf("downgrade: %v", err)
	}
	if code, _ := fx.do(t, "admin", http.MethodPost, "/keys/rotate", url.Values{"project": {"proj-a"}}); code != http.StatusFound {
		t.Errorf("downgraded account = %d, want 302 (its cookie must already be dead)", code)
	}
}

// TestSuperadminSpansEveryOrg proves the flag is the difference: the operator
// reaches both tenants and the operator pages, and a client never does.
func TestSuperadminSpansEveryOrg(t *testing.T) {
	fx := openTenancyServer(t)
	for _, path := range []string{
		"/?" + url.Values{"org": {"client-a"}}.Encode(),
		"/?" + url.Values{"org": {"client-b"}}.Encode(),
		"/orgs", "/keys", "/settings",
	} {
		if code, _ := fx.do(t, "super", http.MethodGet, path, nil); code != http.StatusOK {
			t.Errorf("super GET %s = %d, want 200", path, code)
		}
	}
}

// TestMemberCreateIsAudited is the end-to-end path this increment exists for:
// the operator creates one viewer, it logs in, it sees its own project, and the
// action is on the audit trail.
func TestMemberCreateIsAudited(t *testing.T) {
	fx := openTenancyServer(t)
	form := url.Values{
		"org": {"client-a"}, "email": {"new-viewer@example.com"},
		"password": {"new-viewer-password"}, "role": {"viewer"},
	}
	if code, body := fx.do(t, "super", http.MethodPost, "/orgs/member/create", form); code != http.StatusOK {
		t.Fatalf("create member = %d, want 200 (rendered orgs page): %s", code, firstLine(body))
	}
	u, err := fx.st.UserByEmail("new-viewer@example.com")
	if err != nil {
		t.Fatalf("read created user: %v", err)
	}
	if u.IsSuperadmin {
		t.Fatal("a created client account must not be a super-admin")
	}
	if role, _ := fx.st.UserRoleInOrg(u.ID, store.DefaultOrgID); role != "" {
		t.Fatal("a created client account must not join the default org")
	}
	fx.cookies["fresh"] = loginCookie(t, fx.srv.URL, "new-viewer@example.com", "new-viewer-password")
	code, body := fx.do(t, "fresh", http.MethodGet, "/", nil)
	if code != http.StatusOK {
		t.Fatalf("the new viewer GET / = %d, want 200", code)
	}
	if !strings.Contains(body, "proj-a") || strings.Contains(body, "proj-b") {
		t.Error("the new viewer must see its own project only")
	}
	actions, err := fx.st.AdminActions(10)
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	found := false
	for _, a := range actions {
		if a.Action == "org.member.create" {
			found = true
		}
	}
	if !found {
		t.Error("creating a member must leave an audit line")
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return s[:i]
	}
	return s
}
