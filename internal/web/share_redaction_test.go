package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// S6 guard 5, read half: a real share token must never carry staff identity or
// free-text triage notes. Removing the ShareMode redaction turns this red.
func TestShareLinkRedactsTriagePII(t *testing.T) {
	fx := openTenancyServer(t)

	staff, err := fx.st.CreateOrgUser("staff-secret@orga.test", "pw-secret-123", fx.ids.orgA, store.RoleOwner)
	if err != nil {
		t.Fatalf("staff user: %v", err)
	}
	if err := fx.st.SetIssueAssignee(fx.ids.issueA, staff); err != nil {
		t.Fatalf("assign: %v", err)
	}
	if err := fx.st.RecordIssueAction("owner-a@example.com", "issue.note", fx.ids.issueA, "INTERNAL_ISSUE_NOTE_992"); err != nil {
		t.Fatalf("note: %v", err)
	}
	if err := fx.st.RecordIssueAction("owner-a@example.com", "issue.resolve", fx.ids.issueA, "INTERNAL_RESOLVE_NOTE_991"); err != nil {
		t.Fatalf("resolve note: %v", err)
	}
	if err := fx.st.SetResolved(fx.ids.issueA, true); err != nil {
		t.Fatalf("resolve: %v", err)
	}

	_, token := seedShare(t, fx, fx.ids.orgA, "", "Accountability review", 0)
	base := "/share/" + token
	forbidden := []string{"staff-secret@orga.test", "owner-a@example.com", "INTERNAL_RESOLVE_NOTE_991", "INTERNAL_ISSUE_NOTE_992"}

	resp, body := anonGet(t, fx, base+"/issues/"+itoa64(fx.ids.issueA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("share issue = %d, want 200", resp.StatusCode)
	}
	noLeak(t, "share issue", body, forbidden...)
	if !strings.Contains(body, "Resolved") {
		t.Fatal("the share page must still say the issue was resolved")
	}

	resp, body = anonGet(t, fx, base+"/digest")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("share digest = %d, want 200", resp.StatusCode)
	}
	noLeak(t, "share digest", body, forbidden...)
}
