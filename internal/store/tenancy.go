package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Instance-wide tenancy. One boolean makes an account a super-admin; every
// other account is bounded by its org_members rows. Roles were already stored
// by the earlier multi-tenancy increment — this file makes them load-bearing.
//
// The upgrade rule is the delicate part. Every account that existed before this
// column became load-bearing is an operator account, so all of them are promoted
// exactly once. The sentinel row is the guard: a second boot finds it and does
// nothing, which is what stops a client viewer created later from being promoted
// on the next restart.

// SettingTenancyMigrated is the one-shot sentinel for the super-admin backfill.
// It is written with plain SQL, never through SetSetting, because it is not an
// operator-tunable key and must not appear on /settings.
const SettingTenancyMigrated = "tenancy_superadmin_migrated"

var (
	// ErrLastSuperadmin refuses an action that would leave the instance with no
	// account able to reach /settings, /orgs or /keys.
	ErrLastSuperadmin = errors.New("tenancy: the instance must keep at least one super-admin")
	// ErrEmailTaken reports a duplicate account rather than a raw SQLite error.
	ErrEmailTaken = errors.New("tenancy: that email already has an account")
)

// User is a dashboard account: the identity part of a session.
type User struct {
	ID                 int64
	Email              string
	IsSuperadmin       bool
	SessionsValidAfter int64
}

// UserOrg is one org membership: the tenant and the role inside it.
type UserOrg struct {
	OrgID int64
	Name  string
	Slug  string
	Role  string
}

// migrateSuperadmin promotes every pre-existing account once, guarded by a
// settings sentinel. It runs after the schema step (users exists) and before
// SeedMemberships (which now only seeds super-admins).
func migrateSuperadmin(db *sql.DB) error {
	res, err := db.Exec(`INSERT OR IGNORE INTO settings (key, value, updated_at)
		VALUES (?, '1', ?)`, SettingTenancyMigrated, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("tenancy sentinel: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("tenancy sentinel: %w", err)
	}
	if n == 0 {
		return nil
	}
	if _, err := db.Exec(`UPDATE users SET is_superadmin = 1`); err != nil {
		return fmt.Errorf("tenancy backfill: %w", err)
	}
	return nil
}

const userColumns = `id, email, is_superadmin, sessions_valid_after`

func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var u User
	var super int64
	if err := row.Scan(&u.ID, &u.Email, &super, &u.SessionsValidAfter); err != nil {
		return nil, err
	}
	u.IsSuperadmin = super == 1
	return &u, nil
}

// UserByEmail resolves a session identity. sql.ErrNoRows means the account was
// deleted, which the gate treats as "no session".
func (s *Store) UserByEmail(email string) (*User, error) {
	return scanUser(s.rdb.QueryRow(`SELECT `+userColumns+` FROM users WHERE email = ?`, email))
}

// UserByID resolves an account for the member-management pages.
func (s *Store) UserByID(id int64) (*User, error) {
	return scanUser(s.rdb.QueryRow(`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// CountSuperadmins reports how many instance-wide accounts remain.
func (s *Store) CountSuperadmins() (int, error) {
	var n int
	err := s.rdb.QueryRow(`SELECT COUNT(*) FROM users WHERE is_superadmin = 1`).Scan(&n)
	return n, err
}

// SetSuperadmin flips the instance-wide flag. Demoting the last super-admin is
// refused: nobody would be left able to create an org or rotate a key.
func (s *Store) SetSuperadmin(userID int64, v bool) error {
	if !v {
		n, err := s.CountSuperadmins()
		if err != nil {
			return err
		}
		if n <= 1 {
			return ErrLastSuperadmin
		}
	}
	_, err := s.wdb.Exec(`UPDATE users SET is_superadmin = ? WHERE id = ?`, boolInt(v), userID)
	return err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// UserOrgs lists a user's memberships with the org name and slug, ordered by org
// name so "the first assigned org" is a stable default.
func (s *Store) UserOrgs(userID int64) ([]UserOrg, error) {
	rows, err := s.rdb.Query(`SELECT o.id, o.name, o.slug, m.role
		FROM org_members m JOIN orgs o ON o.id = m.org_id
		WHERE m.user_id = ? ORDER BY o.name, o.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserOrg
	for rows.Next() {
		var u UserOrg
		if err := rows.Scan(&u.OrgID, &u.Name, &u.Slug, &u.Role); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateOrgUser creates a client account and its single membership in one
// transaction. The account is never a super-admin and never joins the Default
// org — that is exactly the escalation this increment removes.
func (s *Store) CreateOrgUser(email, password string, orgID int64, role string) (int64, error) {
	if !ValidOrgRole(role) {
		return 0, fmt.Errorf("invalid org role %q", role)
	}
	hash, err := HashPassword(password)
	if err != nil {
		return 0, err
	}
	tx, err := s.wdb.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	res, err := tx.Exec(`INSERT INTO users (email, pw_hash, created_at, is_superadmin)
		VALUES (?, ?, ?, 0)`, strings.TrimSpace(strings.ToLower(email)), hash, now)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return 0, ErrEmailTaken
		}
		return 0, fmt.Errorf("create user: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO org_members (org_id, user_id, role, created_at)
		VALUES (?, ?, ?, ?)`, orgID, id, role, now); err != nil {
		return 0, fmt.Errorf("create membership: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateOrgMemberRole changes one membership and revokes that user's live
// sessions. Without the revoke a downgraded viewer keeps the cookie that was
// minted while they were an owner.
func (s *Store) UpdateOrgMemberRole(orgID, userID int64, role string) error {
	if !ValidOrgRole(role) {
		return fmt.Errorf("invalid org role %q", role)
	}
	if _, err := s.wdb.Exec(`UPDATE org_members SET role = ? WHERE org_id = ? AND user_id = ?`,
		role, orgID, userID); err != nil {
		return fmt.Errorf("update membership: %w", err)
	}
	return s.revokeUserSessions(userID)
}

// RemoveOrgMember drops one membership and revokes that user's sessions.
func (s *Store) RemoveOrgMember(orgID, userID int64) error {
	if _, err := s.wdb.Exec(`DELETE FROM org_members WHERE org_id = ? AND user_id = ?`, orgID, userID); err != nil {
		return fmt.Errorf("remove membership: %w", err)
	}
	return s.revokeUserSessions(userID)
}

// DeleteUser removes an account and every membership. The last super-admin is
// refused, and the deletion itself revokes the cookie: an unknown email resolves
// to a revoked epoch, so the next request is logged out.
func (s *Store) DeleteUser(userID int64) error {
	u, err := s.UserByID(userID)
	if err != nil {
		return err
	}
	if u.IsSuperadmin {
		n, cerr := s.CountSuperadmins()
		if cerr != nil {
			return cerr
		}
		if n <= 1 {
			return ErrLastSuperadmin
		}
	}
	if err := s.revokeUserSessions(userID); err != nil {
		return err
	}
	if _, err := s.wdb.Exec(`DELETE FROM org_members WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("delete memberships: %w", err)
	}
	if _, err := s.wdb.Exec(`DELETE FROM users WHERE id = ?`, userID); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	return nil
}

// revokeUserSessions pushes one user's session epoch forward by email.
func (s *Store) revokeUserSessions(userID int64) error {
	var email string
	err := s.rdb.QueryRow(`SELECT email FROM users WHERE id = ?`, userID).Scan(&email)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return s.RevokeSessions(email)
}
