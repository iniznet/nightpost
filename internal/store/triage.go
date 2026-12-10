package store

import (
	"fmt"
	"time"
)

// Issue accountability (S6). Triage writes land in the existing admin_actions
// ledger under one canonical target, so the timeline needs no second table.

// IssueActionTarget is the admin_actions target for one issue.
func IssueActionTarget(id int64) string { return "issue:" + itoa(id) }

func itoa(v int64) string { return fmt.Sprintf("%d", v) }

// IssueActivity is one timeline row.
type IssueActivity struct {
	Actor     string
	Action    string
	Detail    string
	CreatedAt time.Time
}

// Assignee is one candidate in the assignee picker.
type Assignee struct {
	ID    int64
	Email string
}

// RecordIssueAction writes one triage row with the canonical target.
func (s *Store) RecordIssueAction(actor, action string, issueID int64, detail string) error {
	return s.RecordAdminAction(actor, action, IssueActionTarget(issueID), detail)
}

// IssueTimeline lists an issue's triage rows, newest first.
func (s *Store) IssueTimeline(issueID int64, limit int) ([]IssueActivity, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.rdb.Query(`SELECT actor, action, detail, created_at FROM admin_actions
		WHERE target = ? ORDER BY created_at DESC, id DESC LIMIT ?`, IssueActionTarget(issueID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IssueActivity
	for rows.Next() {
		var a IssueActivity
		var at int64
		if err := rows.Scan(&a.Actor, &a.Action, &a.Detail, &at); err != nil {
			return nil, err
		}
		a.CreatedAt = time.Unix(at, 0)
		out = append(out, a)
	}
	return out, rows.Err()
}

// EligibleAssignees lists the people one issue may be assigned to: members of
// the issue's org, plus a super-admin. Users of other orgs are never returned.
func (s *Store) EligibleAssignees(orgID int64) ([]Assignee, error) {
	rows, err := s.rdb.Query(`SELECT id, email FROM users
		WHERE is_superadmin = 1 OR id IN (SELECT user_id FROM org_members WHERE org_id = ?)
		ORDER BY email`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Assignee
	for rows.Next() {
		var a Assignee
		if err := rows.Scan(&a.ID, &a.Email); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CanAssignToOrg reports whether userID may own an issue in orgID. Zero means
// unassign and is always allowed.
func (s *Store) CanAssignToOrg(userID, orgID int64) bool {
	if userID == 0 {
		return true
	}
	var n int
	err := s.rdb.QueryRow(`SELECT COUNT(*) FROM users
		WHERE id = ? AND (is_superadmin = 1 OR id IN (SELECT user_id FROM org_members WHERE org_id = ?))`,
		userID, orgID).Scan(&n)
	return err == nil && n > 0
}

// IssueAssigneeEmail returns the assignee's email, or "" when unassigned.
func (s *Store) IssueAssigneeEmail(issueID int64) string {
	var email string
	_ = s.rdb.QueryRow(`SELECT u.email FROM issues i JOIN users u ON u.id = i.assignee_user_id
		WHERE i.id = ? AND i.assignee_user_id > 0`, issueID).Scan(&email)
	return email
}

// OrgForProject resolves the org that owns a project, defaulting to the default
// org for a project whose row predates tenant assignment.
func (s *Store) OrgForProject(project string) int64 {
	var org int64
	err := s.rdb.QueryRow(`SELECT COALESCE(org_id, 1) FROM projects WHERE key = ?`, project).Scan(&org)
	if err != nil || org <= 0 {
		return DefaultOrgID
	}
	return org
}
