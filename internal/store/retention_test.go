package store

import (
	"path/filepath"
	"testing"
	"time"
)

// S7 guards: old telemetry leaves, fresh telemetry stays, and the tables that
// are not telemetry are never touched.

// R2-1 guard: the audit ledger is accountability, not telemetry. A 14-day
// telemetry window must not delete triage history, and a multi-year install
// must still be bounded — in chunks, not one giant DELETE.
func TestRunRetentionKeepsAuditInsideTheFloorAndPrunesBeyondIt(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "audit-retention.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	now := time.Now()
	insert := func(ageDays int) {
		t.Helper()
		if _, err := st.wdb.Exec(`INSERT INTO admin_actions (actor, action, target, detail, created_at) VALUES ('a', 'issue.resolve', 'issue:1', 'x', ?)`,
			now.AddDate(0, 0, -ageDays).Unix()); err != nil {
			t.Fatalf("seed audit row at %dd: %v", ageDays, err)
		}
	}
	insert(10)
	insert(200)
	// More than one pruneChunk (500): proves the loop, not just the first pass.
	for i := 0; i < 600; i++ {
		insert(400)
	}

	if _, err := st.RunRetention(14, 100); err != nil {
		t.Fatalf("retention: %v", err)
	}

	var total int64
	if err := st.rdb.QueryRow("SELECT COUNT(*) FROM admin_actions").Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != 2 {
		t.Fatalf("admin_actions = %d, want 2 (10d and 200d rows), so %d rows too many were pruned or kept", total, 2-total)
	}
	floor := now.AddDate(0, 0, -365).Unix()
	var inside int64
	if err := st.rdb.QueryRow("SELECT COUNT(*) FROM admin_actions WHERE created_at >= ?", floor).Scan(&inside); err != nil {
		t.Fatalf("count inside floor: %v", err)
	}
	if inside != 2 {
		t.Fatalf("rows inside the 365-day floor = %d, want 2", inside)
	}
}

func TestRunRetentionPrunesTelemetryTables(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "retention.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()

	old := time.Now().AddDate(0, 0, -40)
	oldSec := old.Unix()
	oldMs := float64(old.UnixMilli())
	freshSec := time.Now().Unix()
	freshMs := float64(time.Now().UnixMilli())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.wdb.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	// More than one chunk of old spans proves the loop, not just the first pass.
	for i := 0; i < 600; i++ {
		exec(`INSERT INTO spans (trace_id, span_id, kind, name, start_ms) VALUES ('t-old', 's', 'server', 'old', ?)`, oldMs)
	}
	exec(`INSERT INTO spans (trace_id, span_id, kind, name, start_ms) VALUES ('t-fresh', 's', 'server', 'fresh', ?)`, freshMs)
	exec(`INSERT INTO sessions (project_key, session_id, started_at) VALUES ('p', 'old', ?)`, oldSec)
	exec(`INSERT INTO sessions (project_key, session_id, started_at) VALUES ('p', 'fresh', ?)`, freshSec)
	exec(`INSERT INTO raw_envelopes (project_key, received_at, route) VALUES ('p', ?, '/ingest')`, oldSec)
	exec(`INSERT INTO raw_envelopes (project_key, received_at, route) VALUES ('p', ?, '/ingest')`, freshSec)
	exec(`INSERT INTO journeys (id, pattern_key, entry_kind, last_seen_at) VALUES (1, 'old-pattern', 'web', ?)`, oldSec)
	exec(`INSERT INTO journeys (id, pattern_key, entry_kind, last_seen_at) VALUES (2, 'fresh-pattern', 'web', ?)`, freshSec)
	for _, id := range []int{1, 2} {
		exec(`INSERT INTO journey_hops (journey_id, position, route_id) VALUES (?, 0, 1)`, id)
	}
	// An orphan hop has no journey to vouch for its age: it is stale by definition.
	exec(`INSERT INTO journey_hops (journey_id, position, route_id) VALUES (999, 0, 1)`)

	// Preservation set: rows that must survive every retention cycle.
	exec(`INSERT INTO admin_actions (actor, action, target, detail, created_at) VALUES ('a', 'project.create', 'p', 'x', ?)`, oldSec)
	exec(`INSERT INTO share_links (org_id, project_key, label, token_hash, created_by, created_at) VALUES (1, '', 'l', 'hash-1', 'a', ?)`, oldSec)

	before := map[string]int64{}
	for _, table := range []string{"admin_actions", "share_links", "alert_channels", "alert_rules", "org_digest_settings", "users", "orgs", "projects"} {
		var n int64
		if err := st.rdb.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		before[table] = n
	}

	if _, err := st.RunRetention(30, 5000); err != nil {
		t.Fatalf("retention: %v", err)
	}

	for _, c := range []struct {
		name  string
		query string
		cut   any
		want  int64
	}{
		{"spans old", `SELECT COUNT(*) FROM spans WHERE start_ms < ?`, oldMs, 0},
		{"spans fresh", `SELECT COUNT(*) FROM spans WHERE start_ms >= ?`, oldMs, 1},
		{"sessions old", `SELECT COUNT(*) FROM sessions WHERE started_at < ?`, oldSec, 0},
		{"sessions fresh", `SELECT COUNT(*) FROM sessions WHERE started_at >= ?`, oldSec, 1},
		{"envelopes old", `SELECT COUNT(*) FROM raw_envelopes WHERE received_at < ?`, oldSec, 0},
		{"envelopes fresh", `SELECT COUNT(*) FROM raw_envelopes WHERE received_at >= ?`, oldSec, 1},
		{"journeys old", `SELECT COUNT(*) FROM journeys WHERE last_seen_at < ?`, oldSec, 0},
		{"journeys fresh", `SELECT COUNT(*) FROM journeys WHERE last_seen_at >= ?`, oldSec, 1},
		{"hops", `SELECT COUNT(*) FROM journey_hops`, 0, 1},
	} {
		var n int64
		args := []any{}
		if c.name != "hops" {
			args = append(args, c.cut)
		}
		if err := st.rdb.QueryRow(c.query, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if n != c.want {
			t.Errorf("%s = %d, want %d", c.name, n, c.want)
		}
	}

	for table, want := range before {
		var n int64
		if err := st.rdb.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
			t.Fatalf("recount %s: %v", table, err)
		}
		if n != want {
			t.Errorf("retention changed %s: %d -> %d", table, want, n)
		}
	}
}
