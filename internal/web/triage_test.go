package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// S6 guards: who owns it, who closed it, why — and who must never see that.

func TestResolveNoteAuditAndTimeline(t *testing.T) {
	fx := openTenancyServer(t)
	path := "/issues/" + strconv.FormatInt(fx.ids.issueA, 10)

	code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/resolve", url.Values{"note": {"fixed by rolling back the cache"}})
	if code != http.StatusSeeOther {
		t.Fatalf("resolve: %d, want 303", code)
	}
	issue, err := fx.st.Issue(fx.ids.issueA)
	if err != nil || !issue.Resolved {
		t.Fatalf("issue not resolved: %+v err=%v", issue, err)
	}
	timeline, err := fx.st.IssueTimeline(fx.ids.issueA, 10)
	if err != nil || len(timeline) == 0 {
		t.Fatalf("timeline empty: %v", err)
	}
	top := timeline[0]
	if top.Action != "issue.resolve" || top.Actor != "owner-a@example.com" || top.Detail != "fixed by rolling back the cache" {
		t.Fatalf("audit row wrong: %+v", top)
	}

	_, body := fx.do(t, "owner-a", http.MethodGet, path, nil)
	if !strings.Contains(body, "fixed by rolling back the cache") || !strings.Contains(body, "Resolved") {
		t.Fatal("the resolution note must render on the issue page")
	}
}

func TestAssignWiringAndCrossOrgGuard(t *testing.T) {
	fx := openTenancyServer(t)
	path := "/issues/" + strconv.FormatInt(fx.ids.issueA, 10)
	toA := strconv.FormatInt(fx.ids.viewerA, 10)
	toB := strconv.FormatInt(fx.ids.viewerB, 10)

	if code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/assign", url.Values{"assignee_user_id": {toA}}); code != http.StatusSeeOther {
		t.Fatalf("assign to org A member: %d, want 303", code)
	}
	g, err := fx.st.IssueGrouping(fx.ids.issueA)
	if err != nil || g.AssigneeUserID != fx.ids.viewerA {
		t.Fatalf("assignee not persisted: %+v err=%v", g, err)
	}

	// A foreign user is refused and the column is untouched.
	if code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/assign", url.Values{"assignee_user_id": {toB}}); code != http.StatusBadRequest {
		t.Fatalf("cross-org assign: %d, want 400", code)
	}
	if g, _ := fx.st.IssueGrouping(fx.ids.issueA); g.AssigneeUserID != fx.ids.viewerA {
		t.Fatalf("a refused assign changed the column: %+v", g)
	}

	_, body := fx.do(t, "owner-a", http.MethodGet, path, nil)
	if !strings.Contains(body, "viewer-a@example.com") {
		t.Fatal("the assignee must render")
	}
	if strings.Contains(body, "viewer-b@example.com") {
		t.Fatal("an org A page must never offer an org B user")
	}
}

func TestNoteValidationAndEscaping(t *testing.T) {
	fx := openTenancyServer(t)
	path := "/issues/" + strconv.FormatInt(fx.ids.issueA, 10)

	if code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/note", url.Values{"note": {"   "}}); code != http.StatusBadRequest {
		t.Fatalf("empty note: %d, want 400", code)
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/note", url.Values{"note": {strings.Repeat("x", 2001)}}); code != http.StatusBadRequest {
		t.Fatalf("over-long note: %d, want 400", code)
	}
	payload := `<script>alert(1)</script>`
	if code, _ := fx.do(t, "owner-a", http.MethodPost, path+"/note", url.Values{"note": {payload}}); code != http.StatusSeeOther {
		t.Fatalf("valid note: %d, want 303", code)
	}
	_, body := fx.do(t, "owner-a", http.MethodGet, path, nil)
	if strings.Contains(body, payload) {
		t.Fatal("a note must never render as live markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Fatal("the escaped note must still be visible")
	}
}

func TestTriageTenancy(t *testing.T) {
	fx := openTenancyServer(t)
	own := "/issues/" + strconv.FormatInt(fx.ids.issueA, 10)
	foreign := "/issues/" + strconv.FormatInt(fx.ids.issueB, 10)

	// A viewer reads the accountability surface with no mutating control.
	code, body := fx.do(t, "viewer-a", http.MethodGet, own, nil)
	if code != http.StatusOK {
		t.Fatalf("viewer issue page: %d", code)
	}
	for _, action := range []string{"/assign", "/note", "/resolve", "/reopen"} {
		if strings.Contains(body, own+action) {
			t.Errorf("a viewer must not see the %s control", action)
		}
	}
	if !strings.Contains(body, "Activity") {
		t.Fatal("a viewer must still see the timeline")
	}

	for _, c := range []struct{ who, path string }{
		{"viewer-a", own + "/assign"},
		{"viewer-a", own + "/note"},
		{"viewer-a", own + "/resolve"},
		{"viewer-a", own + "/reopen"},
	} {
		form := url.Values{"note": {"x"}, "assignee_user_id": {"0"}}
		if code, _ := fx.do(t, c.who, http.MethodPost, c.path, form); code != http.StatusForbidden {
			t.Errorf("viewer %s = %d, want 403", c.path, code)
		}
	}
	for _, p := range []string{foreign + "/note", foreign + "/assign"} {
		if code, _ := fx.do(t, "owner-a", http.MethodPost, p, url.Values{"note": {"x"}, "assignee_user_id": {"0"}}); code != http.StatusNotFound {
			t.Errorf("foreign %s = %d, want 404", p, code)
		}
		if code, _ := fx.do(t, "viewer-a", http.MethodPost, p, url.Values{"note": {"x"}, "assignee_user_id": {"0"}}); code != http.StatusNotFound {
			t.Errorf("viewer foreign %s = %d, want 404", p, code)
		}
	}
}
