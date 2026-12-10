package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// R2-4: source map storage. A map is keyed by (project, release, filename) and
// stored gzipped, because it is the largest row in this database by an order of
// magnitude: one 3 MB map per asset per release.

// ErrSourcemapNotFound is returned when no map is stored for a key.
var ErrSourcemapNotFound = errors.New("sourcemap: not found")

// Sourcemap is one stored map's metadata, without its bytes.
type Sourcemap struct {
	ID         int64
	ProjectKey string
	Release    string
	Filename   string
	SizeBytes  int64
	CreatedAt  time.Time
}

// UpsertSourcemap stores one gzipped map, replacing the previous upload for the
// same (project, release, filename). An upsert, not an insert: a producer that
// re-uploads after a rebuild must not have to delete first.
func (s *Store) UpsertSourcemap(projectKey, release, filename string, gz []byte, sizeBytes int64, created int64) error {
	if projectKey == "" || release == "" || filename == "" {
		return fmt.Errorf("sourcemap: project, release and filename are required")
	}
	if sizeBytes <= 0 {
		return fmt.Errorf("sourcemap: size must be positive")
	}
	_, err := s.wdb.Exec(`INSERT INTO sourcemaps (project_key, release, filename, map_gzip, size_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_key, release, filename) DO UPDATE SET
			map_gzip = excluded.map_gzip, size_bytes = excluded.size_bytes, created_at = excluded.created_at`,
		projectKey, release, filename, gz, sizeBytes, created)
	if err != nil {
		return fmt.Errorf("sourcemap: upsert: %w", err)
	}
	return nil
}

// SourcemapBytes is the stored size of every map in one (project, release)
// bucket, which is what the per-release upload cap is measured against.
func (s *Store) SourcemapBytes(projectKey, release string) (int64, error) {
	var total sql.NullInt64
	err := s.rdb.QueryRow(`SELECT SUM(size_bytes) FROM sourcemaps WHERE project_key = ? AND release = ?`,
		projectKey, release).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("sourcemap: bucket size: %w", err)
	}
	return total.Int64, nil
}

// Sourcemap returns one stored map's gzipped bytes.
func (s *Store) Sourcemap(projectKey, release, filename string) ([]byte, error) {
	var gz []byte
	err := s.rdb.QueryRow(`SELECT map_gzip FROM sourcemaps
		WHERE project_key = ? AND release = ? AND filename = ?`,
		projectKey, release, filename).Scan(&gz)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSourcemapNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("sourcemap: read: %w", err)
	}
	return gz, nil
}

// PruneSourcemapsBefore deletes maps created before cutoff, in the shared
// pruneChunk-sized statements so the single WAL writer keeps serving reads.
func (s *Store) PruneSourcemapsBefore(cutoff time.Time) (int64, error) {
	return pruneChunks(s, "sourcemaps", "created_at < ?", cutoff.Unix())
}
