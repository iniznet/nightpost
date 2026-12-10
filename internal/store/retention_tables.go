package store

import (
	"fmt"
	"time"
)

// S7: bounded retention for the tables nothing pruned. Every delete is a
// 500-row chunk, because the single WAL writer is shared with ingest. The chunk
// size is `pruneChunk` for every table: a per-call `chunk` parameter was passed
// five times and read zero times, so it is gone (R2-3).

func pruneChunks(s *Store, table, where string, args ...any) (int64, error) {
	var total int64
	for {
		q := fmt.Sprintf("DELETE FROM %s WHERE id IN (SELECT id FROM %s WHERE %s LIMIT %d)",
			table, table, where, pruneChunk)
		res, err := s.wdb.Exec(q, args...)
		if err != nil {
			return total, fmt.Errorf("prune %s: %w", table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < pruneChunk {
			return total, nil
		}
	}
}

// PruneSpansBefore deletes trace spans older than cutoff. spans.start_ms is
// epoch milliseconds, not seconds.
func (s *Store) PruneSpansBefore(cutoff time.Time) (int64, error) {
	return pruneChunks(s, "spans", "start_ms < ?", float64(cutoff.UnixMilli()))
}

// auditFloorDays is the minimum age an admin_actions row must reach before any
// retention setting may delete it.
//
// The ledger answers "who closed this, and why", which is an accountability
// record, not telemetry: a 14-day telemetry window must not erase the triage
// history of a defect somebody is still arguing about (iniznet/nightpost#31).
const auditFloorDays = 365

// PruneAdminActionsBefore deletes audit rows older than cutoff, in the shared
// pruneChunk-sized statements. It walks idx_admin_actions(created_at DESC), so
// the range is already indexed and no new index is needed.
func (s *Store) PruneAdminActionsBefore(cutoff time.Time) (int64, error) {
	return pruneChunks(s, "admin_actions", "created_at < ?", cutoff.Unix())
}

// PruneSessionsBefore deletes reader sessions that started before cutoff.
func (s *Store) PruneSessionsBefore(cutoff time.Time) (int64, error) {
	return pruneChunks(s, "sessions", "started_at < ?", cutoff.Unix())
}

// PruneRawEnvelopesBefore deletes stored ingest envelopes older than cutoff.
func (s *Store) PruneRawEnvelopesBefore(cutoff time.Time) (int64, error) {
	return pruneChunks(s, "raw_envelopes", "received_at < ?", cutoff.Unix())
}

// PruneJourneysBefore removes journeys whose last activity predates cutoff,
// then sweeps hops whose journey is gone. Hops carry no timestamp of their own,
// so the journey's last_seen_at decides; an orphan is always stale by
// definition.
func (s *Store) PruneJourneysBefore(cutoff time.Time) (journeys, hops int64, err error) {
	journeys, err = pruneChunks(s, "journeys", "last_seen_at < ?", cutoff.Unix())
	if err != nil {
		return 0, 0, err
	}
	for {
		res, derr := s.wdb.Exec(`DELETE FROM journey_hops WHERE rowid IN (
			SELECT h.rowid FROM journey_hops h
			LEFT JOIN journeys j ON j.id = h.journey_id
			WHERE j.id IS NULL LIMIT ?)`, pruneChunk)
		if derr != nil {
			return journeys, hops, fmt.Errorf("prune journey hops: %w", derr)
		}
		n, aerr := res.RowsAffected()
		if aerr != nil {
			return journeys, hops, aerr
		}
		hops += n
		if n < pruneChunk {
			return journeys, hops, nil
		}
	}
}
