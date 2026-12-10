package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ShareLink is one scoped read-only client link. The token itself is never
// stored: only its SHA-256, so a stolen database cannot mint a working URL.
type ShareLink struct {
	ID         int64
	OrgID      int64
	ProjectKey string
	Label      string
	TokenHash  string
	CreatedBy  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	RevokedAt  time.Time
	LastUsedAt time.Time
}

// ErrShareLinkNotFound is the one answer for a missing, revoked, expired or
// foreign link. A caller must never learn which of those it was.
var ErrShareLinkNotFound = errors.New("share link not found")

// shareTouchWindowSec debounces last_used_at writes. A share link is read-only
// and often open on a wall display; one UPDATE per view would put every refresh
// on the single SQLite writer for no benefit.
const shareTouchWindowSec = 300

// CreateShareLink stores a new link. A non-empty project must belong to the org,
// so a forged form field cannot widen a link to another tenant.
func (s *Store) CreateShareLink(orgID int64, projectKey, label, tokenHash, createdBy string, expiresAt int64) (int64, error) {
	label = strings.TrimSpace(label)
	tokenHash = strings.TrimSpace(tokenHash)
	projectKey = strings.TrimSpace(projectKey)

	if orgID <= 0 {
		return 0, errors.New("share link: org is required")
	}
	if label == "" {
		return 0, errors.New("share link: a label is required")
	}
	if len(tokenHash) != 64 {
		return 0, errors.New("share link: token hash must be 64 hex characters")
	}

	if projectKey != "" {
		keys, err := s.ProjectsInOrg(orgID)
		if err != nil {
			return 0, err
		}
		found := false
		for _, k := range keys {
			if k == projectKey {
				found = true
				break
			}
		}
		if !found {
			return 0, fmt.Errorf("share link: project %q is not in that org", projectKey)
		}
	}

	res, err := s.wdb.Exec(`INSERT INTO share_links
		(org_id, project_key, label, token_hash, created_by, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		orgID, projectKey, label, tokenHash, createdBy, time.Now().Unix(), expiresAt)
	if err != nil {
		return 0, fmt.Errorf("share link: %w", err)
	}
	return res.LastInsertId()
}

// ListShareLinks returns an org's links, newest first. The hash is never part of
// the management view, so this is the projection the UI gets.
func (s *Store) ListShareLinks(orgID int64) ([]ShareLink, error) {
	rows, err := s.rdb.Query(`SELECT id, org_id, project_key, label, created_by,
		created_at, expires_at, revoked_at, last_used_at
		FROM share_links WHERE org_id = ? ORDER BY created_at DESC, id DESC`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ShareLink, 0, 4)
	for rows.Next() {
		var l ShareLink
		var created, expires, revoked, used int64
		if err := rows.Scan(&l.ID, &l.OrgID, &l.ProjectKey, &l.Label, &l.CreatedBy,
			&created, &expires, &revoked, &used); err != nil {
			return nil, err
		}
		l.CreatedAt = unixTime(created)
		l.ExpiresAt = unixTime(expires)
		l.RevokedAt = unixTime(revoked)
		l.LastUsedAt = unixTime(used)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ShareLinkByHash resolves a live link. Revoked and expired rows answer the same
// error as a missing one, so the caller cannot tell them apart.
func (s *Store) ShareLinkByHash(tokenHash string) (ShareLink, error) {
	var l ShareLink
	var created, expires, revoked, used int64

	err := s.rdb.QueryRow(`SELECT id, org_id, project_key, label, token_hash, created_by,
		created_at, expires_at, revoked_at, last_used_at
		FROM share_links WHERE token_hash = ?`, tokenHash).
		Scan(&l.ID, &l.OrgID, &l.ProjectKey, &l.Label, &l.TokenHash, &l.CreatedBy,
			&created, &expires, &revoked, &used)
	if err == sql.ErrNoRows {
		return ShareLink{}, ErrShareLinkNotFound
	}
	if err != nil {
		return ShareLink{}, err
	}

	now := time.Now().Unix()
	if revoked != 0 || (expires != 0 && expires <= now) {
		return ShareLink{}, ErrShareLinkNotFound
	}

	l.CreatedAt = unixTime(created)
	l.ExpiresAt = unixTime(expires)
	l.RevokedAt = unixTime(revoked)
	l.LastUsedAt = unixTime(used)
	return l, nil
}

// TouchShareLink records use, at most once per debounce window.
func (s *Store) TouchShareLink(id, now int64) error {
	_, err := s.wdb.Exec(`UPDATE share_links SET last_used_at = ?
		WHERE id = ? AND (last_used_at = 0 OR last_used_at <= ?)`,
		now, id, now-shareTouchWindowSec)
	return err
}

// RevokeShareLink is scoped by org: an id from another tenant answers
// ErrShareLinkNotFound rather than a permission error.
func (s *Store) RevokeShareLink(orgID, id, now int64) error {
	res, err := s.wdb.Exec(`UPDATE share_links SET revoked_at = ?
		WHERE id = ? AND org_id = ? AND revoked_at = 0`, now, id, orgID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrShareLinkNotFound
	}
	return nil
}

// Revoked reports whether the link was revoked. Templates use it: a zero
// time.Time is a struct, and a struct is always truthy in a template.
func (l ShareLink) Revoked() bool { return !l.RevokedAt.IsZero() }

// Expired reports whether the link past its expiry. Zero means "never".
func (l ShareLink) Expired() bool {
	return !l.ExpiresAt.IsZero() && l.ExpiresAt.Before(time.Now())
}

// Active reports whether the link can still serve a page.
func (l ShareLink) Active() bool { return !l.Revoked() && !l.Expired() }

func unixTime(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}
