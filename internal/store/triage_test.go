package store

import (
	"testing"
)

// R2-1 guards: a triage state change and its audit row are ONE write.
//
// The defect these tests pin: resolve/assign committed the state change first
// and then logged a failed audit insert, so the ledger could silently miss the
// only record of who closed an issue (iniznet/nightpost#31).

func seedIssue(t *testing.T, st *Store) int64 {
	t.Helper()
	fp := ForException("QueryException", "audit fixture", "App\\Handler:handle")
	id, err := st.RecordError("audit-proj", "QueryException", "audit fixture", fp, "production", "error",
		map[string]any{"k": "v"})
	if err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	return id
}

func auditRows(t *testing.T, st *Store, action string) int {
	t.Helper()
	var n int
	if err := st.rdb.QueryRow("SELECT COUNT(*) FROM admin_actions WHERE action = ?", action).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", action, err)
	}
	return n
}

// failAudit installs a trigger that aborts every admin_actions insert carrying
// action, then returns the inverse so the happy path can run afterwards.
func failAudit(t *testing.T, st *Store, action string) func() {
	t.Helper()
	if _, err := st.wdb.Exec("CREATE TRIGGER audit_boom BEFORE INSERT ON admin_actions WHEN NEW.action = '" + action + "' BEGIN SELECT RAISE(ABORT, 'boom'); END"); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	return func() {
		if _, err := st.wdb.Exec("DROP TRIGGER audit_boom"); err != nil {
			t.Fatalf("drop trigger: %v", err)
		}
	}
}

func TestSetResolvedWithAuditRollsBackWhenTheAuditFails(t *testing.T) {
	st := newTestStore(t)
	id := seedIssue(t, st)

	heal := failAudit(t, st, "issue.resolve")

	if err := st.SetResolvedWithAudit(id, true, "ops@example.com", "closing it"); err == nil {
		t.Fatalf("expected an error when the audit insert aborts")
	}
	var resolved int
	var resolvedAt int64
	if err := st.rdb.QueryRow("SELECT resolved, resolved_at FROM issues WHERE id = ?", id).Scan(&resolved, &resolvedAt); err != nil {
		t.Fatalf("read issue: %v", err)
	}
	if resolved != 0 || resolvedAt != 0 {
		t.Fatalf("state change survived a failed audit: resolved=%d resolved_at=%d", resolved, resolvedAt)
	}
	if n := auditRows(t, st, "issue.resolve"); n != 0 {
		t.Fatalf("audit rows after a failed insert = %d, want 0", n)
	}

	heal()

	if err := st.SetResolvedWithAudit(id, true, "ops@example.com", "closing it"); err != nil {
		t.Fatalf("happy path: %v", err)
	}
	if err := st.rdb.QueryRow("SELECT resolved, resolved_at FROM issues WHERE id = ?", id).Scan(&resolved, &resolvedAt); err != nil {
		t.Fatalf("reread issue: %v", err)
	}
	if resolved != 1 || resolvedAt == 0 {
		t.Fatalf("happy path did not resolve: resolved=%d resolved_at=%d", resolved, resolvedAt)
	}
	if n := auditRows(t, st, "issue.resolve"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
	var actor, detail string
	if err := st.rdb.QueryRow("SELECT actor, detail FROM admin_actions WHERE action = 'issue.resolve'").Scan(&actor, &detail); err != nil {
		t.Fatalf("read audit row: %v", err)
	}
	if actor != "ops@example.com" || detail != "closing it" {
		t.Fatalf("audit row = (%q, %q)", actor, detail)
	}

	// Reopening clears the stamp, exactly like SetResolved(false).
	if err := st.SetResolvedWithAudit(id, false, "ops@example.com", ""); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := st.rdb.QueryRow("SELECT resolved, resolved_at FROM issues WHERE id = ?", id).Scan(&resolved, &resolvedAt); err != nil {
		t.Fatalf("read reopened: %v", err)
	}
	if resolved != 0 || resolvedAt != 0 {
		t.Fatalf("reopen left resolved=%d resolved_at=%d", resolved, resolvedAt)
	}
	if n := auditRows(t, st, "issue.reopen"); n != 1 {
		t.Fatalf("reopen audit rows = %d, want 1", n)
	}
}

func TestSetIssueAssigneeWithAuditRollsBackWhenTheAuditFails(t *testing.T) {
	st := newTestStore(t)
	id := seedIssue(t, st)

	heal := failAudit(t, st, "issue.assign")

	if err := st.SetIssueAssigneeWithAudit(id, 7, "ops@example.com", "assigned to seven@example.com"); err == nil {
		t.Fatalf("expected an error when the audit insert aborts")
	}
	var assignee int64
	if err := st.rdb.QueryRow("SELECT assignee_user_id FROM issues WHERE id = ?", id).Scan(&assignee); err != nil {
		t.Fatalf("read issue: %v", err)
	}
	if assignee != 0 {
		t.Fatalf("assignment survived a failed audit: assignee_user_id=%d", assignee)
	}

	heal()

	if err := st.SetIssueAssigneeWithAudit(id, 7, "ops@example.com", "assigned to seven@example.com"); err != nil {
		t.Fatalf("happy path: %v", err)
	}
	if err := st.rdb.QueryRow("SELECT assignee_user_id FROM issues WHERE id = ?", id).Scan(&assignee); err != nil {
		t.Fatalf("reread issue: %v", err)
	}
	if assignee != 7 {
		t.Fatalf("assignee = %d, want 7", assignee)
	}
	if n := auditRows(t, st, "issue.assign"); n != 1 {
		t.Fatalf("audit rows = %d, want 1", n)
	}
}
