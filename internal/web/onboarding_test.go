package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/ingest"
)

// S5 guards: the verdict must go red when the invariant breaks, and the page
// must never show a verdict the registry does not support.

func seedProject(t *testing.T, key string) {
	t.Helper()
	ingest.Metrics.RegisterProject(key)
	t.Cleanup(func() { ingest.Metrics.RemoveProject(key) })
}

// Guard 1-3 (engine): the most recent refusal decides the verdict, and each
// refusal is distinguishable.
func TestDiagnoseVerdicts(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name string
		snap ingest.Snapshot
		want string
	}{
		{"waiting", ingest.Snapshot{}, "Waiting for first event"},
		{"auth", ingest.Snapshot{LastAuthRejectAt: 200}, "Auth failing"},
		{"cors", ingest.Snapshot{LastAuthRejectAt: 100, LastCORSRejectAt: 200}, "CORS blocked"},
		{"throttle", ingest.Snapshot{LastCORSRejectAt: 100, LastRateLimitAt: 200}, "Throttled"},
		{"payload", ingest.Snapshot{LastRateLimitAt: 100, LastRejectedAt: 200}, "Rejected payload"},
		{"connected", ingest.Snapshot{LastErrorAt: 200}, "Connected"},
		{"accepted-after-refusal", ingest.Snapshot{LastAuthRejectAt: 100, LastReleaseAt: 200}, "Connected"},
	}
	for _, c := range cases {
		got, detail := diagnose(c.snap, now)
		if got != c.want {
			t.Errorf("%s: verdict %q, want %q", c.name, got, c.want)
		}
		if strings.TrimSpace(detail) == "" {
			t.Errorf("%s: a verdict must carry an actionable detail", c.name)
		}
	}
}

// Guard 1 (surface): a refused key renders "Auth failing", and the presented
// value never appears on the page.
func TestSetupPageRendersAuthFailing(t *testing.T) {
	fx := openTenancyServer(t)
	seedProject(t, "proj-a")
	ingest.Metrics.AuthRejected("proj-a")

	code, body := fx.do(t, "owner-a", http.MethodGet, "/keys/setup?project=proj-a", nil)
	if code != http.StatusOK {
		t.Fatalf("setup page: %d", code)
	}
	if !strings.Contains(body, "Auth failing") {
		t.Fatal("a refused key must render Auth failing")
	}
	if strings.Contains(body, "secret-key-value") {
		t.Fatal("the setup page must never echo a key value")
	}
}

// Guard 3 (surface): a throttled project shows on /keys for its org ...
func TestKeysShowsThrottledAndNotUnknown(t *testing.T) {
	fx := openTenancyServer(t)
	seedProject(t, "proj-a")
	ingest.Metrics.RateLimited("proj-a")
	seedProject(t, "proj-b")
	ingest.Metrics.RateLimited("proj-b")

	code, body := fx.do(t, "owner-a", http.MethodGet, "/keys", nil)
	if code != http.StatusOK {
		t.Fatalf("/keys: %d", code)
	}
	if !strings.Contains(body, "Throttled") {
		t.Fatal("/keys must surface a throttled project")
	}
	if strings.Contains(body, "_unknown") {
		t.Fatal("an org page must never render the global _unknown bucket")
	}
}

// ... and the super-admin table is the only place _unknown appears.
func TestSettingsShowsUnknownBucket(t *testing.T) {
	fx := openTenancyServer(t)
	ingest.Metrics.AuthRejected("not-a-registered-project")

	code, body := fx.do(t, "super", http.MethodGet, "/settings", nil)
	if code != http.StatusOK {
		t.Fatalf("/settings: %d", code)
	}
	if !strings.Contains(body, "_unknown") || !strings.Contains(body, "global bucket") {
		t.Fatal("/settings must label the global _unknown bucket")
	}
}

// Guard 6: a project created through /keys/create admits its new key with no
// wait for the cache TTL.
func TestKeyCreateAdmitsImmediately(t *testing.T) {
	fx := openTenancyServer(t)

	code, body := fx.do(t, "owner-a", http.MethodPost, "/keys/create", url.Values{"project": {"proj-new"}})
	if code != http.StatusOK {
		t.Fatalf("create: %d", code)
	}
	m := regexp.MustCompile(`New key for <b class="mono">proj-new</b>: <code class="mono">([^<]+)</code>`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("create must render the new key once")
	}
	key := m[1]

	// Same store, fresh gate: this is the 5s window the guard closes.
	gate := ingest.NewKeyGate(fx.st, time.Minute)
	var admitted bool
	handler := ingest.WithKeyGate(gate, ingest.PathProject, func(w http.ResponseWriter, r *http.Request) {
		admitted = true
		w.WriteHeader(http.StatusOK)
	})

	send := func(presented string) int {
		admitted = false
		req := httptest.NewRequest(http.MethodPost, "/ingest/proj-new/error", strings.NewReader("{}"))
		req.SetPathValue("project", "proj-new")
		req.Header.Set("X-Monitor-Key", presented)
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec.Code
	}
	if got := send(key); got != http.StatusOK || !admitted {
		t.Fatalf("new key admitted with %d (hit=%v), want 200", got, admitted)
	}
	before := 0
	for _, s := range ingest.Metrics.Snapshot() {
		if s.ProjectKey == "proj-new" {
			before = int(s.AuthRejected)
		}
	}
	if got := send("wrong-key"); got != http.StatusUnauthorized {
		t.Fatalf("a wrong key must 401, got %d", got)
	}
	after := 0
	for _, s := range ingest.Metrics.Snapshot() {
		if s.ProjectKey == "proj-new" {
			after = int(s.AuthRejected)
		}
	}
	if after != before+1 {
		t.Fatalf("auth rejection moved from %d to %d, want +1", before, after)
	}
}

// Guard 7: tenancy holds on every new surface.
func TestOnboardingTenancy(t *testing.T) {
	fx := openTenancyServer(t)

	for _, c := range []struct {
		who, method, path string
		form              url.Values
		want              int
	}{
		{"viewer-a", http.MethodGet, "/keys/setup?project=proj-a", nil, http.StatusForbidden},
		{"viewer-a", http.MethodPost, "/keys/create", url.Values{"project": {"proj-x"}}, http.StatusForbidden},
		{"viewer-a", http.MethodGet, "/settings", nil, http.StatusForbidden},
		{"owner-a", http.MethodGet, "/settings", nil, http.StatusForbidden},
		{"owner-a", http.MethodGet, "/keys/setup?project=proj-b", nil, http.StatusNotFound},
	} {
		code, _ := fx.do(t, c.who, c.method, c.path, c.form)
		if code != c.want {
			t.Errorf("%s %s %s = %d, want %d", c.who, c.method, c.path, code, c.want)
		}
	}

	// An org owner sees only its own projects, and cannot create in another.
	_, body := fx.do(t, "owner-a", http.MethodGet, "/keys", nil)
	if !strings.Contains(body, "proj-a") || strings.Contains(body, "proj-b") {
		t.Error("owner-a must see proj-a and never proj-b")
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/keys/create", url.Values{"project": {"proj-b2"}, "org": {"client-b"}}); code != http.StatusOK {
		t.Fatalf("create returned %d", code)
	}
	orgB, err := fx.st.OrgBySlug("client-b")
	if err != nil {
		t.Fatalf("org b: %v", err)
	}
	if keys, err := fx.st.ProjectsInOrg(orgB.ID); err == nil {
		for _, k := range keys {
			if k == "proj-b2" {
				t.Fatal("an org owner must not create into another org")
			}
		}
	}

	// The share tree never exposes the keys surface.
	if code := anonDo(t, fx, http.MethodGet, "/share/bogus-token/keys"); code != http.StatusNotFound {
		t.Errorf("/share/{token}/keys = %d, want 404", code)
	}
}
