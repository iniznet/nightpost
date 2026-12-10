package web

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// The multi-project performance guards (R2-2a-5, part of #33).
//
// The fixture is the keyset one: Org A owns api and web, Org B owns billing. Each
// seed names its project inside the route pattern, so a merged table that shows
// both patterns proves the set read and a leaked one proves the tenant bound.

func seedMultiPerformance(t *testing.T, fx *multiFixture) {
	t.Helper()
	now := time.Now()
	for _, p := range []string{"api", "web", "billing"} {
		svc, err := fx.st.UpsertService(p, p+"-svc", "sveltekit", "production", true)
		if err != nil {
			t.Fatalf("service %s: %v", p, err)
		}
		route, err := fx.st.UpsertRoute(svc, "GET", "/"+p+"/slow", "http")
		if err != nil {
			t.Fatalf("route %s: %v", p, err)
		}
		if err := fx.st.InsertSpans([]store.TraceSpan{{
			TraceID: "t-" + p, SpanID: "s-" + p, ServiceID: svc, RouteID: route,
			Kind: "document", Name: "GET /" + p + "/slow", StartMs: 0,
			DurationMs: 900, Status: "ok", CreatedAt: now,
		}}); err != nil {
			t.Fatalf("spans %s: %v", p, err)
		}
		if _, err := fx.st.RecordProfile(store.ProfileInput{
			ProjectKey: p, Type: store.ProfileTypeRequest, Name: "/" + p + "/slow",
			DurationMs: 900, TraceID: "t-" + p, ServiceID: svc, RouteID: route,
			Environment: "production",
		}); err != nil {
			t.Fatalf("profile %s: %v", p, err)
		}
	}
	if err := fx.st.RecomputeJourneys(now.Add(-time.Hour), now.Add(time.Hour)); err != nil {
		t.Fatalf("recompute journeys: %v", err)
	}
}

// Guard 1: both pages carry the org's whole set, with and without the explicit
// all-projects value, and never the foreign org.
func TestMultiProjectPerformanceAggregates(t *testing.T) {
	fx := openMultiServer(t)
	seedMultiPerformance(t, fx)
	for _, path := range []string{"/performance", "/performance/routes"} {
		for _, suffix := range []string{"", "?project=all"} {
			code, body := fx.do(t, "viewer-a@example.com", path+suffix)
			if code != http.StatusOK {
				t.Errorf("%s%s: status %d, want 200", path, suffix, code)
				continue
			}
			for _, want := range []string{"/api/slow", "/web/slow"} {
				if !strings.Contains(body, want) {
					t.Errorf("%s%s: missing %q from the caller's own set", path, suffix, want)
				}
			}
			if strings.Contains(body, "billing") {
				t.Errorf("%s%s: leaks the foreign org", path, suffix)
			}
		}
	}
}

// Guard 2: a named project narrows both pages, and a foreign key is not found.
func TestMultiProjectPerformanceNarrows(t *testing.T) {
	fx := openMultiServer(t)
	seedMultiPerformance(t, fx)
	for _, path := range []string{"/performance?project=api", "/performance/routes?project=api"} {
		code, body := fx.do(t, "viewer-a@example.com", path)
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", path, code)
		}
		if !strings.Contains(body, "/api/slow") || strings.Contains(body, "/web/slow") {
			t.Errorf("%s: did not narrow to the named project", path)
		}
	}
	for _, path := range []string{"/performance?project=billing", "/performance/routes?project=billing"} {
		if code, _ := fx.do(t, "viewer-a@example.com", path); code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", path, code)
		}
	}
}

// Guard 3: an org-scoped share link reads both projects; a project-scoped token
// stays pinned to its own.
func TestMultiProjectPerformanceShare(t *testing.T) {
	fx := openMultiServer(t)
	seedMultiPerformance(t, fx)
	for _, path := range []string{"/performance", "/performance/routes"} {
		code, body := fx.do(t, "", "/share/"+fx.tokenOrg+path)
		if code != http.StatusOK {
			t.Fatalf("org link %s: status %d", path, code)
		}
		for _, want := range []string{"/api/slow", "/web/slow"} {
			if !strings.Contains(body, want) {
				t.Errorf("org link %s is missing %q", path, want)
			}
		}
		if strings.Contains(body, "/billing/slow") {
			t.Errorf("org link %s leaks the foreign org", path)
		}
		pinned := "/share/" + fx.tokenAPI + path
		code, body = fx.do(t, "", pinned)
		if code != http.StatusOK || !strings.Contains(body, "/api/slow") || strings.Contains(body, "/web/slow") {
			t.Errorf("project link %s escaped its project (status %d)", path, code)
		}
		if code, _ := fx.do(t, "", pinned+"?project=web"); code != http.StatusNotFound {
			t.Errorf("project link %s asked for web: status %d, want 404", path, code)
		}
	}
}

// Guard 4: a single-project org renders neither the org-wide strip nor another
// project's route. This is the byte-identity promise stated as behaviour.
func TestSingleProjectPerformanceKeepsItsScope(t *testing.T) {
	fx := openMultiServer(t)
	seedMultiPerformance(t, fx)
	code, body := fx.do(t, "viewer-b@example.com", "/performance/routes")
	if code != http.StatusOK {
		t.Fatalf("routes: status %d", code)
	}
	if strings.Contains(body, "p95 vs previous window") {
		t.Error("a single-project org rendered the org-wide strip")
	}
	if !strings.Contains(body, "/billing/slow") || strings.Contains(body, "/api/slow") {
		t.Error("a single-project org did not stay inside its own project")
	}
}

// Guard 5: every set read fails closed on an empty set, so a lost scope reads
// nothing instead of every tenant.
func TestPerformanceSetReadsFailClosed(t *testing.T) {
	fx := openMultiServer(t)
	seedMultiPerformance(t, fx)
	if rows, err := fx.st.RouteIndexForProjects(nil, 24, 50); err != nil || len(rows) != 0 {
		t.Errorf("RouteIndexForProjects(nil) = %d rows, err %v", len(rows), err)
	}
	if rows, err := fx.st.JourneysForProjects(nil, "", 50); err != nil || len(rows) != 0 {
		t.Errorf("JourneysForProjects(nil) = %d rows, err %v", len(rows), err)
	}
	if n, _, _, _, err := fx.st.RequestStatsForProjects(nil, 24); err != nil || n != 0 {
		t.Errorf("RequestStatsForProjects(nil) = %d, err %v", n, err)
	}
	if d, err := fx.st.RequestP95DeltaForProjects(nil, 24); err != nil || d.Now != 0 || d.Prev != 0 {
		t.Errorf("RequestP95DeltaForProjects(nil) = %+v, err %v", d, err)
	}
}

// Guard 6: the set p95 is recomputed over the merged sample. Twenty fast samples
// plus one slow outlier keep the org p95 fast; averaging or taking the max of two
// per-project p95s would report the outlier as the org's p95.
func TestRequestStatsForProjectsMergesSamples(t *testing.T) {
	fx := openMultiServer(t)
	for i := 0; i < 20; i++ {
		if _, err := fx.st.RecordProfile(store.ProfileInput{
			ProjectKey: "api", Type: store.ProfileTypeRequest, Name: "/api/fast", DurationMs: 10,
			Environment: "production",
		}); err != nil {
			t.Fatalf("api profile: %v", err)
		}
	}
	if _, err := fx.st.RecordProfile(store.ProfileInput{
		ProjectKey: "web", Type: store.ProfileTypeRequest, Name: "/web/slow", DurationMs: 1000,
		Environment: "production",
	}); err != nil {
		t.Fatalf("web profile: %v", err)
	}
	n, p50, p95, _, err := fx.st.RequestStatsForProjects([]string{"api", "web"}, 24)
	if err != nil {
		t.Fatalf("set stats: %v", err)
	}
	if n != 21 {
		t.Fatalf("count = %d, want 21", n)
	}
	if p50 != 10 || p95 != 10 {
		t.Fatalf("merged p50/p95 = %v/%v, want 10/10 — a p95 of p95s reports the outlier", p50, p95)
	}
	// The single-project read still answers its own window, unchanged.
	if _, _, singleP95, _, err := fx.st.RequestStats("web", 24); err != nil || singleP95 != 1000 {
		t.Fatalf("single-project p95 = %v (err %v), want 1000", singleP95, err)
	}
}
