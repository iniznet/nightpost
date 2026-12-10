package store

import (
	"fmt"
	"time"
)

// ProjectTelemetryState is the persisted half of the ingest diagnostics: the
// last time each signal arrived for one project. Counters stay in memory, so a
// per-event write never touches the ingest path (S5).
type ProjectTelemetryState struct {
	ProjectKey    string
	LastErrorAt   int64
	LastProfileAt int64
	LastQueryAt   int64
	LastJobAt     int64
	LastReleaseAt int64
	LastLogAt     int64
	UpdatedAt     int64
}

// LoadProjectTelemetryStates hydrates the in-memory registry at boot, so
// "connected, last seen 3 h ago" survives a restart.
func (s *Store) LoadProjectTelemetryStates() (map[string]ProjectTelemetryState, error) {
	rows, err := s.rdb.Query(`SELECT project_key, last_error_at, last_profile_at, last_query_at,
		last_job_at, last_release_at, last_log_at, updated_at FROM project_telemetry_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]ProjectTelemetryState{}
	for rows.Next() {
		var t ProjectTelemetryState
		if err := rows.Scan(&t.ProjectKey, &t.LastErrorAt, &t.LastProfileAt, &t.LastQueryAt,
			&t.LastJobAt, &t.LastReleaseAt, &t.LastLogAt, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out[t.ProjectKey] = t
	}
	return out, rows.Err()
}

// UpsertProjectTelemetryStates writes the dirty projects in one small
// transaction. The flusher calls it at a human pace, never per event.
func (s *Store) UpsertProjectTelemetryStates(batch []ProjectTelemetryState) error {
	if len(batch) == 0 {
		return nil
	}
	tx, err := s.wdb.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().Unix()
	stmt, err := tx.Prepare(`INSERT INTO project_telemetry_state
		(project_key, last_error_at, last_profile_at, last_query_at, last_job_at,
		 last_release_at, last_log_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_key) DO UPDATE SET
		 last_error_at = excluded.last_error_at,
		 last_profile_at = excluded.last_profile_at,
		 last_query_at = excluded.last_query_at,
		 last_job_at = excluded.last_job_at,
		 last_release_at = excluded.last_release_at,
		 last_log_at = excluded.last_log_at,
		 updated_at = excluded.updated_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, t := range batch {
		if _, err := stmt.Exec(t.ProjectKey, t.LastErrorAt, t.LastProfileAt, t.LastQueryAt,
			t.LastJobAt, t.LastReleaseAt, t.LastLogAt, now); err != nil {
			return fmt.Errorf("telemetry upsert %q: %w", t.ProjectKey, err)
		}
	}
	return tx.Commit()
}

// DeleteProjectTelemetry forgets a project that no longer exists.
func (s *Store) DeleteProjectTelemetry(projectKey string) error {
	_, err := s.wdb.Exec(`DELETE FROM project_telemetry_state WHERE project_key = ?`, projectKey)
	return err
}
