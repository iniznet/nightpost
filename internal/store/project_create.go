package store

import (
	"errors"
	"time"
)

// ErrProjectExists reports a create that collided with an existing project.
var ErrProjectExists = errors.New("project already exists")

// CreateProjectInOrg registers a project inside one org and reports whether it
// was created. An existing key is never re-homed: the caller reports the
// collision instead of silently moving a tenant's project.
func (s *Store) CreateProjectInOrg(key string, orgID int64) (bool, error) {
	now := time.Now().Unix()
	res, err := s.wdb.Exec(`INSERT INTO projects (key, ingest_key, created_at, rotated_at, org_id)
		VALUES (?, '', ?, 0, ?) ON CONFLICT(key) DO NOTHING`, key, now, orgID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, ErrProjectExists
	}
	return true, nil
}
