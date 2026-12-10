package web

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// The triage-speed guards (R2-3).
//
// The fixture is the multi-project one: Org A owns api and web, Org B owns
// billing. Every write is proved against the state it changes, not against the
// status code alone.

func openTriageServer(t *testing.T) *multiFixture {
	t.Helper()
	fx := openMultiServer(t)
	if _, err := fx.st.CreateOrgUser("owner-a@example.com", "owner-password", fx.orgA, store.RoleOwner); err != nil {
		t.Fatalf("owner a: %v", err)
	}
	fx.cookies["owner-a@example.com"] = loginCookie(t, fx.srv.URL, "owner-a@example.com", "owner-password")
	return fx
}

// post drives a form submission as one signed-in account.
func (f *multiFixture) post(t *testing.T, email, path string, form url.Values) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if email != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: f.cookies[email]})
	}
	resp, err := noRedirect().Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

// firstIssue resolves the newest issue of one project.
func firstIssue(t *testing.T, st *store.Store, project string) store.Issue {
	t.Helper()
	list, err := st.Issues(store.IssueQuery{Project: project, Limit: 50})
	if err != nil || len(list) == 0 {
		t.Fatalf("issues %s: %d rows, err %v", project, len(list), err)
	}
	return list[0]
}

// issueByFingerprint resolves one seeded issue by its fingerprint.
func issueByFingerprint(t *testing.T, st *store.Store, project, fp string) int64 {
	t.Helper()
	list, err := st.Issues(store.IssueQuery{Project: project, Limit: 200})
	if err != nil {
		t.Fatalf("issues %s: %v", project, err)
	}
	for _, is := range list {
		if is.Fingerprint == fp {
			return is.ID
		}
	}
	t.Fatalf("no issue with fingerprint %q in %s", fp, project)
	return 0
}

// Guard 1: a mute writes its stamp and its audit row, and the list hides it.
func TestIssueIgnoreWritesStateAndAudit(t *testing.T) {
	fx := openTriageServer(t)
	issue := firstIssue(t, fx.st, "api")
	code, _ := fx.post(t, "owner-a@example.com", "/issues/"+itoa(issue.ID)+"/ignore", url.Values{
		"preset": {"24h"}, "reason": {"tracked in ticket 7"},
	})
	if code != http.StatusSeeOther {
		t.Fatalf("ignore: status %d", code)
	}
	g, err := fx.st.IssueGrouping(issue.ID)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.IgnoredUntil == 0 {
		t.Fatal("the mute stamp was not written")
	}
	timeline, err := fx.st.IssueTimeline(issue.ID, 20)
	if err != nil {
		t.Fatalf("timeline: %v", err)
	}
	found := false
	for _, a := range timeline {
		if a.Action == "issue.ignore" && strings.Contains(a.Detail, "ticket 7") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no issue.ignore audit row with the reason: %+v", timeline)
	}
	// The mute hides the row from the list until it lapses.
	list, err := fx.st.Issues(store.IssueQuery{Project: "api", Limit: 50})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, row := range list {
		if row.ID == issue.ID {
			t.Error("a muted issue is still on the list")
		}
	}
}

// Guard 2: a viewer cannot mute, and a foreign issue is not found.
func TestIssueIgnoreRefusesViewerAndForeign(t *testing.T) {
	fx := openTriageServer(t)
	apiIssue := firstIssue(t, fx.st, "api")
	if code, _ := fx.post(t, "viewer-a@example.com", "/issues/"+itoa(apiIssue.ID)+"/ignore", url.Values{"preset": {"24h"}}); code != http.StatusForbidden {
		t.Errorf("viewer mute: status %d, want 403", code)
	}
	billing := firstIssue(t, fx.st, "billing")
	if code, _ := fx.post(t, "viewer-a@example.com", "/issues/"+itoa(billing.ID)+"/ignore", url.Values{"preset": {"24h"}}); code != http.StatusNotFound {
		t.Errorf("foreign mute: status %d, want 404", code)
	}
	g, err := fx.st.IssueGrouping(billing.ID)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.IgnoredUntil != 0 {
		t.Error("a foreign issue was muted")
	}
}

// Guard 3: a merge across two orgs answers 404 and mutates nothing.
func TestIssueMergeRejectsCrossOrg(t *testing.T) {
	fx := openTriageServer(t)
	apiIssue := firstIssue(t, fx.st, "api")
	billing := firstIssue(t, fx.st, "billing")
	code, _ := fx.post(t, "owner-a@example.com", "/issues/"+itoa(apiIssue.ID)+"/merge", url.Values{
		"duplicate_id": {itoa(billing.ID)},
	})
	if code != http.StatusNotFound {
		t.Fatalf("cross-org merge: status %d, want 404", code)
	}
	g, err := fx.st.IssueGrouping(billing.ID)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.MergedInto != 0 {
		t.Fatal("a cross-org merge mutated the foreign issue")
	}
}

// Guard 4: merge and unmerge both land their audit rows.
func TestIssueMergeAndUnmergeAreAudited(t *testing.T) {
	fx := openTriageServer(t)
	primary := firstIssue(t, fx.st, "api")
	if _, err := fx.st.RecordError("api", "Duplicate", "same defect, new fingerprint", "fp-dup", "production", "error", nil); err != nil {
		t.Fatalf("seed duplicate: %v", err)
	}
	duplicate := issueByFingerprint(t, fx.st, "api", "fp-dup")
	if code, _ := fx.post(t, "owner-a@example.com", "/issues/"+itoa(primary.ID)+"/merge", url.Values{
		"duplicate_id": {itoa(duplicate)},
	}); code != http.StatusSeeOther {
		t.Fatalf("merge: status %d", code)
	}
	g, err := fx.st.IssueGrouping(duplicate)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.MergedInto != primary.ID {
		t.Fatalf("duplicate points at %d, want %d", g.MergedInto, primary.ID)
	}
	if code, _ := fx.post(t, "owner-a@example.com", "/issues/"+itoa(duplicate)+"/unmerge", url.Values{}); code != http.StatusSeeOther {
		t.Fatalf("unmerge: status %d", code)
	}
	g, err = fx.st.IssueGrouping(duplicate)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.MergedInto != 0 {
		t.Fatalf("unmerge left the pointer at %d", g.MergedInto)
	}
	for _, c := range []struct {
		id   int64
		want map[string]bool
	}{
		{primary.ID, map[string]bool{"issue.merge": true}},
		{duplicate, map[string]bool{"issue.merge": true, "issue.unmerge": true}},
	} {
		timeline, err := fx.st.IssueTimeline(c.id, 50)
		if err != nil {
			t.Fatalf("timeline %d: %v", c.id, err)
		}
		got := map[string]bool{}
		for _, a := range timeline {
			got[a.Action] = true
		}
		for action := range c.want {
			if !got[action] {
				t.Errorf("issue %d timeline is missing %s: %+v", c.id, action, timeline)
			}
		}
	}
}

// Guard 5: one foreign id aborts the whole bulk submission and mutates neither.
func TestBulkTriageIsAtomicAcrossOrgs(t *testing.T) {
	fx := openTriageServer(t)
	apiIssue := firstIssue(t, fx.st, "api")
	billing := firstIssue(t, fx.st, "billing")
	form := url.Values{"action": {"resolve"}}
	form.Add("issue_id", itoa(apiIssue.ID))
	form.Add("issue_id", itoa(billing.ID))
	if code, _ := fx.post(t, "owner-a@example.com", "/issues/bulk", form); code != http.StatusNotFound {
		t.Fatalf("mixed-org bulk: status %d, want 404", code)
	}
	for _, c := range []struct {
		id   int64
		name string
	}{
		{apiIssue.ID, "api"},
		{billing.ID, "billing"},
	} {
		timeline, err := fx.st.IssueTimeline(c.id, 20)
		if err != nil {
			t.Fatalf("timeline %s: %v", c.name, err)
		}
		for _, a := range timeline {
			if a.Action == "issue.resolve" {
				t.Errorf("the %s issue was resolved by an aborted submission", c.name)
			}
		}
	}
}

// Guard 6: a legitimate bulk resolve reaches every selected row and audits each.
func TestBulkTriageResolvesEverySelectedRow(t *testing.T) {
	fx := openTriageServer(t)
	apiIssue := firstIssue(t, fx.st, "api")
	if _, err := fx.st.RecordError("api", "Second", "another defect", "fp-second", "production", "error", nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	second := issueByFingerprint(t, fx.st, "api", "fp-second")
	form := url.Values{"action": {"resolve"}}
	form.Add("issue_id", itoa(apiIssue.ID))
	form.Add("issue_id", itoa(second))
	if code, _ := fx.post(t, "owner-a@example.com", "/issues/bulk", form); code != http.StatusSeeOther {
		t.Fatalf("bulk resolve: status %d", code)
	}
	for _, id := range []int64{apiIssue.ID, second} {
		issue, err := fx.st.Issue(id)
		if err != nil {
			t.Fatalf("issue %d: %v", id, err)
		}
		if !issue.Resolved {
			t.Errorf("issue %d was not resolved", id)
		}
		timeline, _ := fx.st.IssueTimeline(id, 20)
		found := false
		for _, a := range timeline {
			if a.Action == "issue.resolve" {
				found = true
			}
		}
		if !found {
			t.Errorf("issue %d has no audit row", id)
		}
	}
}

// Guard 7: a viewer gets 403 on bulk, and no bulk bar is rendered for them.
func TestBulkTriageRefusesViewer(t *testing.T) {
	fx := openTriageServer(t)
	issue := firstIssue(t, fx.st, "api")
	form := url.Values{"action": {"resolve"}, "issue_id": {itoa(issue.ID)}}
	if code, _ := fx.post(t, "viewer-a@example.com", "/issues/bulk", form); code != http.StatusForbidden {
		t.Fatalf("viewer bulk: status %d, want 403", code)
	}
	if _, body := fx.do(t, "viewer-a@example.com", "/errors"); strings.Contains(body, "/issues/bulk") {
		t.Error("a viewer was offered the bulk form")
	}
	if _, body := fx.do(t, "owner-a@example.com", "/errors"); !strings.Contains(body, "/issues/bulk") {
		t.Error("an owner was not offered the bulk form")
	}
}

// Guard 8: a share token cannot post a triage write.
func TestShareCannotPostTriage(t *testing.T) {
	fx := openTriageServer(t)
	issue := firstIssue(t, fx.st, "api")
	if code, _ := fx.post(t, "", "/share/"+fx.tokenAPI+"/issues/"+itoa(issue.ID)+"/ignore", url.Values{"preset": {"24h"}}); code != http.StatusMethodNotAllowed {
		t.Fatalf("share write: status %d, want 405", code)
	}
	g, err := fx.st.IssueGrouping(issue.ID)
	if err != nil {
		t.Fatalf("grouping: %v", err)
	}
	if g.IgnoredUntil != 0 {
		t.Fatal("a share request changed the mute stamp")
	}
}

// Guard 9: the wire context renders, redacts its secrets, and a share link gets
// neither the user block nor the headers nor the extra map.
func TestWireContextRendersAndRedacts(t *testing.T) {
	fx := openTriageServer(t)
	payload := map[string]any{
		"message":    "checkout blew up",
		"stack":      "TypeError: boom\n    at pay (/assets/app.js:10:5)",
		"tags":       map[string]any{"release": "v9", "plan": "pro"},
		"runtime":    map[string]any{"name": "chrome", "version": "120"},
		"user":       map[string]any{"id": "u-1", "email": "reader@example.com"},
		"user_id":    "u-1",
		"breadcrumbs": []any{map[string]any{"category": "ui.click", "message": "pressed pay"}},
		"extra":      map[string]any{"cart_id": "c-9", "token": "extra-secret"},
		"request": map[string]any{
			"url": "https://shop.example/checkout",
			"headers": map[string]any{
				"authorization": "Bearer super-secret-token",
				"cookie":        "sid=super-secret-cookie",
				"password":      "super-secret-password",
				"accept":        "application/json",
			},
		},
	}
	id, err := fx.st.RecordError("api", "TypeError", "checkout blew up", "fp-wire", "production", "error", payload)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	code, body := fx.do(t, "owner-a@example.com", "/issues/"+itoa(id))
	if code != http.StatusOK {
		t.Fatalf("detail: status %d", code)
	}
	for _, want := range []string{"release", "v9", "chrome", "reader@example.com", "ui.click", "cart_id", "application/json", "[redacted]"} {
		if !strings.Contains(body, want) {
			t.Errorf("the detail page is missing %q", want)
		}
	}
	for _, secret := range []string{"super-secret-token", "super-secret-cookie", "super-secret-password", "extra-secret"} {
		if strings.Contains(body, secret) {
			t.Errorf("the detail page leaked %q", secret)
		}
	}
	// The share view keeps the safe half and drops the staff half.
	code, shared := fx.do(t, "", "/share/"+fx.tokenAPI+"/issues/"+itoa(id))
	if code != http.StatusOK {
		t.Fatalf("share detail: status %d", code)
	}
	for _, want := range []string{"release", "v9", "chrome"} {
		if !strings.Contains(shared, want) {
			t.Errorf("the share view is missing %q", want)
		}
	}
	for _, secret := range []string{"reader@example.com", "request headers", "cart_id", "super-secret"} {
		if strings.Contains(shared, secret) {
			t.Errorf("the share view leaked %q", secret)
		}
	}
}
