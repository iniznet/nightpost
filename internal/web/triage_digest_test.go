package web

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

// Guard 6: the weekly digest carries this org's resolved issues and their
// notes, and nothing from another org.
func TestWeeklyDigestResolvedThisWeek(t *testing.T) {
	fx := openTenancyServer(t)

	if err := fx.st.RecordIssueAction("owner-a@example.com", "issue.resolve", fx.ids.issueA, "rolled back the cache"); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := fx.st.SetResolved(fx.ids.issueA, true); err != nil {
		t.Fatalf("resolve a: %v", err)
	}
	if err := fx.st.SetResolved(fx.ids.issueB, true); err != nil {
		t.Fatalf("resolve b: %v", err)
	}

	dg, err := fx.st.BuildWeeklyDigest(fx.ids.orgA, time.Now())
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if len(dg.Resolved) != 1 {
		t.Fatalf("org A digest holds %d resolved issues, want 1", len(dg.Resolved))
	}
	if dg.Resolved[0].ID != fx.ids.issueA || dg.Resolved[0].Note != "rolled back the cache" {
		t.Fatalf("wrong resolved row: %+v", dg.Resolved[0])
	}
	for _, r := range dg.Resolved {
		if r.Project == "proj-b" {
			t.Fatal("org A digest carried an org B issue")
		}
	}
}

// Guard 5 (route half): the share tree has no mutating triage route at all.
func TestShareTreeRejectsTriageWrites(t *testing.T) {
	fx := openTenancyServer(t)
	for _, p := range []string{"/note", "/assign"} {
		path := "/share/bogus-token/issues/" + itoa64(fx.ids.issueA) + p
		if code := anonDo(t, fx, http.MethodPost, path); code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want 405", path, code)
		}
	}
}

func itoa64(v int64) string { return strconv.FormatInt(v, 10) }
