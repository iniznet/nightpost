package store

import (
	"database/sql"
	"fmt"
	"strings"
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

// recordIssueActionTx is RecordIssueAction on a caller's transaction.
//
// Triage writes its state change and its audit row together: an audit row that
// cannot be written used to be logged and dropped while the state change had
// already committed, so "who closed it" had a hole exactly when the database
// was unhappy (iniznet/nightpost#31).
func recordIssueActionTx(tx *sql.Tx, actor, action string, issueID int64, detail string) error {
	_, err := tx.Exec("INSERT INTO admin_actions (actor, action, target, detail, created_at) VALUES (?, ?, ?, ?, CAST(strftime('%s','now') AS INTEGER))",
		actor, action, IssueActionTarget(issueID), detail)
	if err != nil {
		return fmt.Errorf("audit %s on issue %d: %w", action, issueID, err)
	}
	return nil
}

// SetResolvedWithAudit resolves or reopens an issue and records who did it, in
// ONE transaction. It matches SetResolved's resolved_at semantics: resolving
// stamps the current time, reopening clears it to 0.
func (s *Store) SetResolvedWithAudit(id int64, resolved bool, actor, note string) error {
	if id <= 0 {
		return fmt.Errorf("resolve issue: id is required")
	}
	action := "issue.reopen"
	if resolved {
		action = "issue.resolve"
	}
	tx, err := s.wdb.Begin()
	if err != nil {
		return fmt.Errorf("%s: begin: %w", action, err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`UPDATE issues SET resolved = ?, resolved_at = CASE WHEN ? = 1 THEN CAST(strftime('%s','now') AS INTEGER) ELSE 0 END WHERE id = ?`, resolved, resolved, id); err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if err := recordIssueActionTx(tx, actor, action, id, note); err != nil {
		return err
	}
	return tx.Commit()
}

// SetIssueAssigneeWithAudit binds an issue to one user id (0 unassigns) and
// records who did it, in ONE transaction.
func (s *Store) SetIssueAssigneeWithAudit(id, userID int64, actor, detail string) error {
	if id <= 0 {
		return fmt.Errorf("assign issue: id is required")
	}
	if userID < 0 {
		return fmt.Errorf("assign issue: user id cannot be negative")
	}
	tx, err := s.wdb.Begin()
	if err != nil {
		return fmt.Errorf("assign issue: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("UPDATE issues SET assignee_user_id = ? WHERE id = ?", userID, id); err != nil {
		return fmt.Errorf("assign issue: %w", err)
	}
	if err := recordIssueActionTx(tx, actor, "issue.assign", id, detail); err != nil {
		return err
	}
	return tx.Commit()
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

// ---------------------------------------------------------------------------
// R2-3: triage speed. Every write below lands its state change and its audit row
// in ONE transaction, because "who muted it, and why" must not depend on the
// database being happy a second time.

// ignorePresets are the mute windows the triage form offers, in hours. "off" and
// the empty value unmute and are not in the map.
var ignorePresets = map[string]int64{"1h": 1, "24h": 24, "7d": 168}

// IgnoreUntil resolves a preset name to a unix stamp. The second result reports
// whether the name was recognised, so a handler refuses a typo instead of
// silently unmuting the row.
func IgnoreUntil(preset string, now time.Time) (int64, bool) {
	switch preset {
	case "", "off":
		return 0, true
	}
	hours, ok := ignorePresets[preset]
	if !ok {
		return 0, false
	}
	return now.Add(time.Duration(hours) * time.Hour).Unix(), true
}

// SetIssueIgnoredWithAudit mutes one issue until unix and records why, in ONE
// transaction. A zero stamp unmutes.
func (s *Store) SetIssueIgnoredWithAudit(id, until int64, actor, detail string) error {
	if id <= 0 {
		return fmt.Errorf("ignore issue: id is required")
	}
	if until < 0 {
		return fmt.Errorf("ignore issue: stamp cannot be negative")
	}
	tx, err := s.wdb.Begin()
	if err != nil {
		return fmt.Errorf("ignore issue: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("UPDATE issues SET ignored_until = ? WHERE id = ?", until, id); err != nil {
		return fmt.Errorf("ignore issue: %w", err)
	}
	if err := recordIssueActionTx(tx, actor, "issue.ignore", id, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// MergeIssuesWithAudit folds duplicate into primary and records who did it, in
// ONE transaction. The merge itself is the same core MergeIssue runs.
func (s *Store) MergeIssuesWithAudit(primaryID, duplicateID int64, actor, detail string) error {
	tx, err := s.wdb.Begin()
	if err != nil {
		return fmt.Errorf("merge issues: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := mergeIssueTx(tx, primaryID, duplicateID); err != nil {
		return err
	}
	if err := recordIssueActionTx(tx, actor, "issue.merge", duplicateID, detail); err != nil {
		return err
	}
	if err := recordIssueActionTx(tx, actor, "issue.merge", primaryID, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// UnmergeIssueWithAudit clears the pointer and records it, in ONE transaction.
func (s *Store) UnmergeIssueWithAudit(duplicateID int64, actor, detail string) error {
	tx, err := s.wdb.Begin()
	if err != nil {
		return fmt.Errorf("unmerge issue: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(`UPDATE issues SET merged_into = 0 WHERE id = ? AND merged_into <> 0`, duplicateID)
	if err != nil {
		return fmt.Errorf("unmerge issue: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("unmerge issue: %w", err)
	} else if n == 0 {
		return fmt.Errorf("unmerge issue %d: not a merged duplicate", duplicateID)
	}
	if err := recordIssueActionTx(tx, actor, "issue.unmerge", duplicateID, detail); err != nil {
		return err
	}
	return tx.Commit()
}

// Bulk verbs one submission may apply to every selected issue.
const (
	BulkResolve   = "resolve"
	BulkReopen    = "reopen"
	BulkIgnore24h = "ignore"
	BulkAssign    = "assign"
)

// BulkTriage applies one verb to many issues in ONE transaction, writing one
// admin_actions row per issue. It reports how many rows the statement touched,
// which the handler compares against the submitted count so a vanished row is
// visible instead of silently skipped.
func (s *Store) BulkTriage(action string, ids []int64, assignee int64, actor string) (int64, error) {
	if len(ids) == 0 {
		return 0, fmt.Errorf("bulk triage: no issues selected")
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}

	var stmt, audit, detail string
	switch action {
	case BulkResolve:
		stmt = `UPDATE issues SET resolved = 1, resolved_at = CAST(strftime('%s','now') AS INTEGER) WHERE id IN (` + marks + `)`
		audit, detail = "issue.resolve", "bulk resolve"
	case BulkReopen:
		stmt = `UPDATE issues SET resolved = 0, resolved_at = 0 WHERE id IN (` + marks + `)`
		audit, detail = "issue.reopen", "bulk reopen"
	case BulkIgnore24h:
		stmt = `UPDATE issues SET ignored_until = ? WHERE id IN (` + marks + `)`
		args = append([]any{time.Now().Add(24 * time.Hour).Unix()}, args...)
		audit, detail = "issue.ignore", "bulk ignore 24h"
	case BulkAssign:
		if assignee < 0 {
			return 0, fmt.Errorf("bulk triage: bad assignee")
		}
		stmt = `UPDATE issues SET assignee_user_id = ? WHERE id IN (` + marks + `)`
		args = append([]any{assignee}, args...)
		audit, detail = "issue.assign", "bulk assign"
	default:
		return 0, fmt.Errorf("bulk triage: unknown action %q", action)
	}

	tx, err := s.wdb.Begin()
	if err != nil {
		return 0, fmt.Errorf("bulk triage: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.Exec(stmt, args...)
	if err != nil {
		return 0, fmt.Errorf("bulk triage: %w", err)
	}
	for _, id := range ids {
		if err := recordIssueActionTx(tx, actor, audit, id, detail); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("bulk triage: commit: %w", err)
	}
	touched, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return touched, nil
}
