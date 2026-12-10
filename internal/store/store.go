package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"
)

// Store keeps two pools on the same WAL database: one writer connection
// (SQLite allows exactly one concurrent writer) and a small reader pool
// (WAL readers never block the writer or each other). UI queries run on
// the reader pool so ingest writes can never starve a dashboard render.
type Store struct {
	wdb *sql.DB
	rdb *sql.DB

	limMu      sync.Mutex
	limWindows map[string]*limWindow
	// MaxOccPerMin is the live per-fingerprint occurrence cap. It is atomic
	// because the retention loop re-reads it from settings while ingest reads
	// it on every event.
	MaxOccPerMin atomic.Int64

	dropped atomic.Int64
}

type limWindow struct {
	minute   int64
	recorded int
}

// allowOccurrence admits at most MaxOccPerMin occurrence rows per fingerprint
// per minute; past the cap the occurrence insert is skipped while the issue
// upsert still runs, so issue counts stay accurate without row flooding.
func (s *Store) allowOccurrence(fingerprint string) bool {
	capPerMin := int(s.MaxOccPerMin.Load())
	if capPerMin <= 0 {
		return true
	}
	minute := time.Now().Unix() / 60
	s.limMu.Lock()
	defer s.limMu.Unlock()
	w := s.limWindows[fingerprint]
	if w == nil || w.minute != minute {
		w = &limWindow{minute: minute}
		s.limWindows[fingerprint] = w
	}
	if w.recorded >= capPerMin {
		return false
	}
	w.recorded++
	if len(s.limWindows) > 4096 {
		for k, lw := range s.limWindows {
			if lw.minute != minute {
				delete(s.limWindows, k)
			}
		}
	}
	return true
}

// DroppedOccurrences reports occurrence inserts skipped by the cap.
func (s *Store) DroppedOccurrences() int64 { return s.dropped.Load() }

type Issue struct {
	ID             int64
	ProjectKey     string
	Fingerprint    string
	Type           string
	Title          string
	ExceptionClass string
	Level          string
	Environment    string
	Channel        string
	Count          int64
	FirstSeenAt    time.Time
	LastSeenAt     time.Time
	Resolved       bool
}

const dsnPragmas = "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=wal_autocheckpoint(1000)"

// SchemaVersion marks the v2 storage shape introduced by the journeys model.
// The number is informational for operators and tests: the additive column
// and index steps below stay individually idempotent so an upgraded volume
// does not need a reset, while --fresh drops the files and rebuilds from
// scratch. It deliberately does not gate the migrations — the individual
// ALTER/CREATE steps are the source of truth, so a partially upgraded volume
// is completed by the next boot instead of being refused.
const SchemaVersion = 2

func Open(path string) (*Store, error) {
	wdb, err := sql.Open("sqlite", path+dsnPragmas)
	if err != nil {
		return nil, fmt.Errorf("open sqlite writer: %w", err)
	}
	// SQLite allows exactly one concurrent writer: one connection.
	wdb.SetMaxOpenConns(1)
	rdb, err := sql.Open("sqlite", path+dsnPragmas+"&_pragma=cache_size(-65536)")
	if err != nil {
		wdb.Close()
		return nil, fmt.Errorf("open sqlite reader: %w", err)
	}
	// WAL readers are safe concurrently; four connections cover the UI pages.
	rdb.SetMaxOpenConns(4)
	rdb.SetMaxIdleConns(4)
	schema := `
CREATE TABLE IF NOT EXISTS issues (
	id INTEGER PRIMARY KEY,
	project_key TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	type TEXT NOT NULL DEFAULT 'error',
	title TEXT NOT NULL,
	exception_class TEXT,
	level TEXT,
	environment TEXT,
	channel TEXT NOT NULL DEFAULT '',
	count INTEGER NOT NULL DEFAULT 1,
	first_seen_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL,
	resolved INTEGER NOT NULL DEFAULT 0,
	UNIQUE(project_key, fingerprint)
);
CREATE INDEX IF NOT EXISTS idx_issues_last_seen ON issues(last_seen_at DESC);
CREATE TABLE IF NOT EXISTS profiles (
	id INTEGER PRIMARY KEY,
	project_key TEXT NOT NULL,
	type TEXT NOT NULL DEFAULT 'request',
	name TEXT NOT NULL,
	duration_ms REAL NOT NULL,
	environment TEXT,
	spans TEXT,
	hotspots TEXT,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_profiles_created ON profiles(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_profiles_type ON profiles(type, project_key, created_at DESC);
CREATE TABLE IF NOT EXISTS occurrences (
	id INTEGER PRIMARY KEY,
	issue_id INTEGER NOT NULL,
	type TEXT NOT NULL,
	payload TEXT,
	seen_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_occurrences_issue ON occurrences(issue_id, seen_at DESC);`
	if _, err := wdb.Exec(schema); err != nil {
		wdb.Close()
		rdb.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := migrate(wdb); err != nil {
		wdb.Close()
		rdb.Close()
		return nil, err
	}
	// Promote every pre-existing account to super-admin ONCE, guarded by a
	// settings sentinel. It must run before SeedMemberships, which now seeds
	// only super-admins: otherwise a client viewer would become an owner of
	// the default org on the next boot.
	if err := migrateSuperadmin(wdb); err != nil {
		wdb.Close()
		rdb.Close()
		return nil, err
	}
	s := &Store{wdb: wdb, rdb: rdb, limWindows: map[string]*limWindow{}}
	s.MaxOccPerMin.Store(30)
	// the default org and its memberships are seeded BEFORE projects are
	// auto-provisioned, so a producer admitted on first sight already has an
	// org to land in and an upgraded volume is never orphaned.
	if err := s.EnsureDefaultOrg(); err != nil {
		s.Close()
		return nil, fmt.Errorf("seed default org: %w", err)
	}
	if err := s.SeedMemberships(); err != nil {
		s.Close()
		return nil, fmt.Errorf("seed org memberships: %w", err)
	}
	// Auto-provision the projects table from existing event rows so upgraded
	// volumes carry their producers as unsigned legacy projects .
	if err := s.ProvisionProjects(); err != nil {
		s.Close()
		return nil, fmt.Errorf("provision projects: %w", err)
	}
	return s, nil
}

// migrate applies additive migrations idempotently: pre-channel databases
// (volumes created before M3) get the issues.channel column and the stats
// indexes without touching any existing row.
func migrate(db *sql.DB) error {
	for _, m := range []struct{ name, stmt string }{
		{"issues.channel", `ALTER TABLE issues ADD COLUMN channel TEXT NOT NULL DEFAULT ''`},
		{"idx_issues_type", `CREATE INDEX IF NOT EXISTS idx_issues_type ON issues(type, last_seen_at DESC)`},
		// measured a covering composite here (seen_at, issue_id) as a NET LOSS:
		// HourBuckets 213ms -> 87ms, but ingest throughput fell 9,533 -> 6,561
		// events/s and the two issue-list queries doubled (4.6 -> 9.4ms, 23.6 ->
		// 43.3ms). One more index on the hottest table costs more than one query
		// gains, so it is NOT added. The bare (seen_at) index stays.
		{"idx_occurrences_seen", `CREATE INDEX IF NOT EXISTS idx_occurrences_seen ON occurrences(seen_at)`},
		{"profiles.trace_id", `ALTER TABLE profiles ADD COLUMN trace_id TEXT NOT NULL DEFAULT ''`},
		{"idx_profiles_trace", `CREATE INDEX IF NOT EXISTS idx_profiles_trace ON profiles(trace_id, created_at DESC)`},
		{"profiles.tree", `ALTER TABLE profiles ADD COLUMN tree TEXT`},
		{"profiles.spans", `ALTER TABLE profiles ADD COLUMN spans TEXT`},
		{"profiles.hotspots", `ALTER TABLE profiles ADD COLUMN hotspots TEXT`},
		// S5: per-project last-seen, persisted at a human pace. The counters stay
		// in memory, so ingest never writes per event.
		{"project_telemetry_state", `CREATE TABLE IF NOT EXISTS project_telemetry_state (
	project_key TEXT PRIMARY KEY,
	last_error_at INTEGER NOT NULL DEFAULT 0,
	last_profile_at INTEGER NOT NULL DEFAULT 0,
	last_query_at INTEGER NOT NULL DEFAULT 0,
	last_job_at INTEGER NOT NULL DEFAULT 0,
	last_release_at INTEGER NOT NULL DEFAULT 0,
	last_log_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0)`},
		// S4: scoped read-only client links. The token is never stored, only its
		// SHA-256, so a database leak cannot mint a working URL.
		{"share_links", `CREATE TABLE IF NOT EXISTS share_links (
	id INTEGER PRIMARY KEY,
	org_id INTEGER NOT NULL,
	project_key TEXT NOT NULL DEFAULT '',
	label TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	created_by TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL DEFAULT 0,
	revoked_at INTEGER NOT NULL DEFAULT 0,
	last_used_at INTEGER NOT NULL DEFAULT 0)`},
		{"idx_share_links_org", `CREATE INDEX IF NOT EXISTS idx_share_links_org ON share_links(org_id, created_at)`},
		{"projects", `CREATE TABLE IF NOT EXISTS projects (
	key TEXT PRIMARY KEY,
	ingest_key TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL DEFAULT 0,
	rotated_at INTEGER NOT NULL DEFAULT 0)`},
		{"users", `CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	pw_hash TEXT NOT NULL,
	created_at INTEGER NOT NULL DEFAULT 0,
	sessions_valid_after INTEGER NOT NULL DEFAULT 0)`},
		// The instance-wide flag the tenancy increment turns load-bearing. It is
		// added AFTER the table create above, because an ALTER on a table that
		// does not exist yet is the one ordering mistake this slice can make.
		{"users.is_superadmin", `ALTER TABLE users ADD COLUMN is_superadmin INTEGER NOT NULL DEFAULT 0`},
		{"issues.resolved_at", `ALTER TABLE issues ADD COLUMN resolved_at INTEGER NOT NULL DEFAULT 0`},
		// the issues table IS the defect list and is never pruned, while every
		// distinct log message adds a row (measured: 20,000 rows for one chatty app
		// on one day of real volume). Archiving is what bounds it — see
		// ArchiveStaleIssues. The archive guard on the read side is spelled at each
		// of the dashboard's issue queries — see the comment above IssueQuery.
		{"issues.archived_at", `ALTER TABLE issues ADD COLUMN archived_at INTEGER NOT NULL DEFAULT 0`},
		{"alerts_log", `CREATE TABLE IF NOT EXISTS alerts_log (
	id INTEGER PRIMARY KEY,
	channel TEXT NOT NULL,
	rule TEXT NOT NULL,
	target_key TEXT NOT NULL,
	sent_at INTEGER NOT NULL)`},
		{"idx_alerts_target", `CREATE INDEX IF NOT EXISTS idx_alerts_target ON alerts_log(rule, target_key, sent_at DESC)`},
		{"idx_alerts_channel", `CREATE INDEX IF NOT EXISTS idx_alerts_channel ON alerts_log(channel, sent_at DESC)`},
		// The ledger became org-scoped delivery history. Every column is additive
		// and defaulted, so an upgraded volume keeps its cooldown rows and they
		// read as 'sent' — the status the cooldown and the caps count.
		{"alerts_log.org_id", `ALTER TABLE alerts_log ADD COLUMN org_id INTEGER NOT NULL DEFAULT 1`},
		{"alerts_log.status", `ALTER TABLE alerts_log ADD COLUMN status TEXT NOT NULL DEFAULT 'sent'`},
		{"alerts_log.detail", `ALTER TABLE alerts_log ADD COLUMN detail TEXT NOT NULL DEFAULT ''`},
		{"alerts_log.channel_name", `ALTER TABLE alerts_log ADD COLUMN channel_name TEXT NOT NULL DEFAULT ''`},
		{"alerts_log.rule_name", `ALTER TABLE alerts_log ADD COLUMN rule_name TEXT NOT NULL DEFAULT ''`},
		{"idx_alerts_org", `CREATE INDEX IF NOT EXISTS idx_alerts_org ON alerts_log(org_id, sent_at DESC)`},
		{"alert_channels", `CREATE TABLE IF NOT EXISTS alert_channels (
	id INTEGER PRIMARY KEY,
	org_id INTEGER NOT NULL DEFAULT 1,
	name TEXT NOT NULL,
	type TEXT NOT NULL,
	config_json TEXT NOT NULL DEFAULT '{}',
	hourly_cap INTEGER NOT NULL DEFAULT 0,
	daily_ceiling INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0)`},
		{"idx_alert_channels_org", `CREATE INDEX IF NOT EXISTS idx_alert_channels_org ON alert_channels(org_id, name)`},
		{"alert_rules", `CREATE TABLE IF NOT EXISTS alert_rules (
	id INTEGER PRIMARY KEY,
	org_id INTEGER NOT NULL DEFAULT 1,
	name TEXT NOT NULL,
	type TEXT NOT NULL,
	projects_json TEXT NOT NULL DEFAULT '[]',
	channel_ids_json TEXT NOT NULL DEFAULT '[]',
	params_json TEXT NOT NULL DEFAULT '{}',
	cooldown_minutes INTEGER NOT NULL DEFAULT 60,
	muted_until INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0)`},
		{"idx_alert_rules_org", `CREATE INDEX IF NOT EXISTS idx_alert_rules_org ON alert_rules(org_id, name)`},
		// The weekly digest: one schedule per org, one run per org per ISO week.
		// The UNIQUE key is the idempotency guarantee — a week that sent once can
		// never be claimed again, even after a restart.
		{"org_digest_settings", `CREATE TABLE IF NOT EXISTS org_digest_settings (
	org_id INTEGER PRIMARY KEY,
	enabled INTEGER NOT NULL DEFAULT 0,
	channel_id INTEGER NOT NULL DEFAULT 0,
	recipients TEXT NOT NULL DEFAULT '',
	weekday INTEGER NOT NULL DEFAULT 1,
	hour_utc INTEGER NOT NULL DEFAULT 8,
	updated_at INTEGER NOT NULL DEFAULT 0)`},
		{"digest_runs", `CREATE TABLE IF NOT EXISTS digest_runs (
	id INTEGER PRIMARY KEY,
	org_id INTEGER NOT NULL,
	iso_week TEXT NOT NULL,
	status TEXT NOT NULL DEFAULT 'sending',
	attempts INTEGER NOT NULL DEFAULT 0,
	detail TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL DEFAULT 0,
	sent_at INTEGER NOT NULL DEFAULT 0,
	UNIQUE(org_id, iso_week))`},
		{"idx_digest_runs_week", `CREATE INDEX IF NOT EXISTS idx_digest_runs_week ON digest_runs(iso_week, updated_at)`},
		{"query_stats", `CREATE TABLE IF NOT EXISTS query_stats (
	project_key TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	sql TEXT NOT NULL,
	connection TEXT NOT NULL DEFAULT '',
	count INTEGER NOT NULL DEFAULT 1,
	total_ms REAL NOT NULL DEFAULT 0,
	max_ms REAL NOT NULL DEFAULT 0,
	first_seen_at INTEGER NOT NULL,
	last_seen_at INTEGER NOT NULL,
	PRIMARY KEY(project_key, fingerprint))`},
		{"idx_query_stats", `CREATE INDEX IF NOT EXISTS idx_query_stats ON query_stats(last_seen_at DESC)`},
		{"job_stats", `CREATE TABLE IF NOT EXISTS job_stats (
	project_key TEXT NOT NULL,
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	queue TEXT NOT NULL DEFAULT '',
	runs INTEGER NOT NULL DEFAULT 0,
	failures INTEGER NOT NULL DEFAULT 0,
	fail_window_start INTEGER NOT NULL DEFAULT 0,
	failures_24h INTEGER NOT NULL DEFAULT 0,
	seconds_sum REAL NOT NULL DEFAULT 0,
	seconds_count INTEGER NOT NULL DEFAULT 0,
	last_ok_at INTEGER NOT NULL DEFAULT 0,
	last_run_at INTEGER NOT NULL DEFAULT 0,
	last_seconds REAL NOT NULL DEFAULT 0,
	last_status TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(project_key, kind, name))`},
		{"idx_job_stats_run", `CREATE INDEX IF NOT EXISTS idx_job_stats_run ON job_stats(last_run_at DESC)`},
		{"job_stats.last_trace", `ALTER TABLE job_stats ADD COLUMN last_trace TEXT NOT NULL DEFAULT ''`},
		{"releases", `CREATE TABLE IF NOT EXISTS releases (
	id INTEGER PRIMARY KEY,
	project_key TEXT NOT NULL,
	version TEXT NOT NULL,
	environment TEXT,
	released_at INTEGER NOT NULL)`},
		{"idx_releases", `CREATE INDEX IF NOT EXISTS idx_releases ON releases(project_key, released_at DESC)`},
		{"occ_user_id", `ALTER TABLE occurrences ADD COLUMN user_id TEXT NOT NULL DEFAULT ''`},
		{"idx_occ_user", `CREATE INDEX IF NOT EXISTS idx_occ_user ON occurrences(issue_id, user_id)`},
		{"orgs", `CREATE TABLE IF NOT EXISTS orgs (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	slug TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL DEFAULT 0)`},
		{"org_members", `CREATE TABLE IF NOT EXISTS org_members (
	org_id INTEGER NOT NULL,
	user_id INTEGER NOT NULL,
	role TEXT NOT NULL DEFAULT 'viewer',
	created_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(org_id, user_id))`},
		{"projects.org_id", `ALTER TABLE projects ADD COLUMN org_id INTEGER NOT NULL DEFAULT 1`},
		{"idx_projects_org", `CREATE INDEX IF NOT EXISTS idx_projects_org ON projects(org_id)`},
		{"projects.cors_origin", `ALTER TABLE projects ADD COLUMN cors_origin TEXT NOT NULL DEFAULT ''`},
		{"settings", `CREATE TABLE IF NOT EXISTS settings (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at INTEGER NOT NULL DEFAULT 0)`},
		{"issues.group_source", `ALTER TABLE issues ADD COLUMN group_source TEXT NOT NULL DEFAULT 'server'`},
		{"issues.merged_into", `ALTER TABLE issues ADD COLUMN merged_into INTEGER NOT NULL DEFAULT 0`},
		{"issues.assignee_user_id", `ALTER TABLE issues ADD COLUMN assignee_user_id INTEGER NOT NULL DEFAULT 0`},
		{"issues.ignored_until", `ALTER TABLE issues ADD COLUMN ignored_until INTEGER NOT NULL DEFAULT 0`},
		{"profiles.service_id", `ALTER TABLE profiles ADD COLUMN service_id INTEGER`},
		{"profiles.route_id", `ALTER TABLE profiles ADD COLUMN route_id INTEGER`},
		{"profiles.span_id", `ALTER TABLE profiles ADD COLUMN span_id TEXT NOT NULL DEFAULT ''`},
		{"profiles.kind", `ALTER TABLE profiles ADD COLUMN kind TEXT NOT NULL DEFAULT 'request'`},
		{"job_stats.schedule_cron", `ALTER TABLE job_stats ADD COLUMN schedule_cron TEXT`},
		{"job_stats.grace_seconds", `ALTER TABLE job_stats ADD COLUMN grace_seconds INTEGER`},
		{"job_stats.next_expected_at", `ALTER TABLE job_stats ADD COLUMN next_expected_at INTEGER`},
		{"job_stats.registered_at", `ALTER TABLE job_stats ADD COLUMN registered_at INTEGER`},
		{"releases.sessions", `ALTER TABLE releases ADD COLUMN sessions INTEGER`},
		{"releases.crash_sessions", `ALTER TABLE releases ADD COLUMN crash_sessions INTEGER`},
		{"releases.crash_free", `ALTER TABLE releases ADD COLUMN crash_free REAL`},
		{"services", `CREATE TABLE IF NOT EXISTS services (
	id INTEGER PRIMARY KEY,
	project_key TEXT NOT NULL,
	name TEXT NOT NULL,
	runtime TEXT NOT NULL DEFAULT '',
	env TEXT NOT NULL DEFAULT '',
	trusted_traceparent INTEGER NOT NULL DEFAULT 0,
	first_seen_at INTEGER,
	last_seen_at INTEGER,
	UNIQUE(project_key, name))`},
		{"routes", `CREATE TABLE IF NOT EXISTS routes (
	id INTEGER PRIMARY KEY,
	service_id INTEGER NOT NULL,
	method TEXT NOT NULL DEFAULT '',
	pattern TEXT NOT NULL,
	kind TEXT NOT NULL DEFAULT 'http',
	first_seen_at INTEGER,
	last_seen_at INTEGER,
	UNIQUE(service_id, method, pattern))`},
		{"spans", `CREATE TABLE IF NOT EXISTS spans (
	id INTEGER PRIMARY KEY,
	trace_id TEXT NOT NULL,
	span_id TEXT NOT NULL,
	parent_span_id TEXT NOT NULL DEFAULT '',
	service_id INTEGER,
	route_id INTEGER,
	kind TEXT NOT NULL,
	name TEXT NOT NULL,
	start_ms REAL NOT NULL DEFAULT 0,
	duration_ms REAL NOT NULL DEFAULT 0,
	status TEXT NOT NULL DEFAULT 'ok',
	peer_service_id INTEGER,
	attributes TEXT,
	created_at INTEGER)`},
		{"idx_spans_trace", `CREATE INDEX IF NOT EXISTS idx_spans_trace ON spans(trace_id)`},
		{"idx_spans_created", `CREATE INDEX IF NOT EXISTS idx_spans_created ON spans(created_at)`},
		{"idx_spans_service_created", `CREATE INDEX IF NOT EXISTS idx_spans_service_created ON spans(service_id, created_at)`},
		{"journeys", `CREATE TABLE IF NOT EXISTS journeys (
	id INTEGER PRIMARY KEY,
	pattern_key TEXT NOT NULL UNIQUE,
	entry_kind TEXT NOT NULL,
	entry_route_id INTEGER,
	hop_count INTEGER,
	samples INTEGER,
	p50_ms REAL,
	p95_ms REAL,
	first_seen_at INTEGER,
	last_seen_at INTEGER)`},
		{"idx_journeys_entry_p95", `CREATE INDEX IF NOT EXISTS idx_journeys_entry_p95 ON journeys(entry_kind, p95_ms DESC)`},
		{"journey_hops", `CREATE TABLE IF NOT EXISTS journey_hops (
	journey_id INTEGER,
	position INTEGER,
	route_id INTEGER,
	status TEXT,
	p95_ms REAL,
	share REAL,
	PRIMARY KEY(journey_id, position))`},
		{"sessions", `CREATE TABLE IF NOT EXISTS sessions (
	id INTEGER PRIMARY KEY,
	project_key TEXT,
	release TEXT,
	session_id TEXT,
	status TEXT,
	route_id INTEGER,
	started_at INTEGER,
	duration_ms INTEGER,
	UNIQUE(project_key, session_id))`},
		{"idx_sessions_project_started", `CREATE INDEX IF NOT EXISTS idx_sessions_project_started ON sessions(project_key, started_at)`},
		{"raw_envelopes", `CREATE TABLE IF NOT EXISTS raw_envelopes (
	id INTEGER PRIMARY KEY,
	project_key TEXT,
	received_at INTEGER,
	route TEXT,
	accepted INTEGER,
	error TEXT,
	body BLOB)`},
		{"purges", `CREATE TABLE IF NOT EXISTS purges (
	project_key TEXT PRIMARY KEY,
	action TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'queued',
	step INTEGER NOT NULL DEFAULT 0,
	removed INTEGER NOT NULL DEFAULT 0,
	requested_at INTEGER NOT NULL,
	requested_by TEXT NOT NULL DEFAULT '')`},
		{"admin_actions", `CREATE TABLE IF NOT EXISTS admin_actions (
	id INTEGER PRIMARY KEY,
	actor TEXT NOT NULL DEFAULT '',
	action TEXT NOT NULL,
	target TEXT NOT NULL,
	detail TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL)`},
		{"idx_admin_actions", `CREATE INDEX IF NOT EXISTS idx_admin_actions ON admin_actions(created_at DESC)`},
		// S6: the issue timeline reads one target, newest first. Triage volume is
		// human, so this index never touches the ingest write path.
		{"idx_admin_actions_target", `CREATE INDEX IF NOT EXISTS idx_admin_actions_target ON admin_actions(target, created_at DESC)`},
		// R2-3: FTS5 over the four searchable issue columns. External content
		// keeps one copy of the text, and the triggers keep the index in step.
		//
		// The UPDATE trigger names its columns on purpose: occurrence ingest
		// touches count/last_seen_at on the conflict branch, so a bare UPDATE
		// trigger would write to the index on every event. Naming the columns is
		// what makes ingest cost zero FTS writes (TestScaleLatency proves it).
		{"issues_fts", `CREATE VIRTUAL TABLE IF NOT EXISTS issues_fts USING fts5(
	title, exception_class, fingerprint, channel,
	content='issues', content_rowid='id')`},
		// 'rebuild' is the idempotent backfill: an external-content FTS table
		// cannot tell its own indexed rows from the content table's, so a
		// rowid-diff insert would either double-index or index nothing.
		{"issues_fts_backfill", `INSERT INTO issues_fts(issues_fts) VALUES('rebuild')`},
		{"issues_fts_ai", `CREATE TRIGGER IF NOT EXISTS issues_fts_ai AFTER INSERT ON issues BEGIN
	INSERT INTO issues_fts(rowid, title, exception_class, fingerprint, channel)
	VALUES (new.id, new.title, new.exception_class, new.fingerprint, new.channel);
END`},
		{"issues_fts_au", `CREATE TRIGGER IF NOT EXISTS issues_fts_au AFTER UPDATE OF title, exception_class, channel ON issues BEGIN
	INSERT INTO issues_fts(issues_fts, rowid, title, exception_class, fingerprint, channel)
	VALUES ('delete', old.id, old.title, old.exception_class, old.fingerprint, old.channel);
	INSERT INTO issues_fts(rowid, title, exception_class, fingerprint, channel)
	VALUES (new.id, new.title, new.exception_class, new.fingerprint, new.channel);
END`},
		// A purged project deletes issue rows; without this the index would keep
		// pointing at rowids that no longer exist.
		{"issues_fts_ad", `CREATE TRIGGER IF NOT EXISTS issues_fts_ad AFTER DELETE ON issues BEGIN
	INSERT INTO issues_fts(issues_fts, rowid, title, exception_class, fingerprint, channel)
	VALUES ('delete', old.id, old.title, old.exception_class, old.fingerprint, old.channel);
END`},
		// R2-4: one map per (project, release, filename). The row is a gzipped
		// blob, so the caps and the retention window are the only bound on it.
		{"sourcemaps", `CREATE TABLE IF NOT EXISTS sourcemaps (
	id INTEGER PRIMARY KEY,
	project_key TEXT NOT NULL,
	release TEXT NOT NULL,
	filename TEXT NOT NULL,
	map_gzip BLOB NOT NULL,
	size_bytes INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	UNIQUE(project_key, release, filename))`},
		{"idx_sourcemaps_release", `CREATE INDEX IF NOT EXISTS idx_sourcemaps_release ON sourcemaps(project_key, release)`},
		{"idx_sourcemaps_created", `CREATE INDEX IF NOT EXISTS idx_sourcemaps_created ON sourcemaps(created_at)`},
	} {
		if _, err := db.Exec(m.stmt); err != nil {
			// Idempotent: only "already applied" failures may pass through.
			if strings.Contains(err.Error(), "duplicate column") || strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("migrate %s: %w", m.name, err)
		}
	}
	return nil
}

// Ping reports whether the read pool answers. The readiness probe needs a
// real query rather than a cached handle, because a store whose file vanished
// still hands out connections.
func (s *Store) Ping() error {
	var one int
	return s.rdb.QueryRow(`SELECT 1`).Scan(&one)
}

func (s *Store) Close() error {
	err := s.wdb.Close()
	if err2 := s.rdb.Close(); err == nil {
		err = err2
	}
	return err
}

// RecordError stores one exception occurrence, folding it into an existing
// issue with the same fingerprint (count+1, last_seen_at bumped) or creating
// a new issue row.
func (s *Store) RecordError(projectKey, exceptionClass, message, fingerprint, environment, level string, payload any) (int64, error) {
	now := time.Now().Unix()
	// RETURNING id, not LastInsertId: an upsert that took the conflict
	// branch performs no insert, so the connection-wide last-insert rowid
	// still points at the previous occurrence row from another table.
	var issueID int64
	err := s.wdb.QueryRow(`INSERT INTO issues
		(project_key, fingerprint, type, title, exception_class, level, environment, count, first_seen_at, last_seen_at)
		VALUES (?, ?, 'error', ?, ?, ?, ?, 1, ?, ?)
		ON CONFLICT(project_key, fingerprint) DO UPDATE SET
			count = count + 1, last_seen_at = excluded.last_seen_at,
			archived_at = 0
		RETURNING id`,
		projectKey, fingerprint, truncate(message, 240), exceptionClass, level, environment, now, now).Scan(&issueID)
	if err != nil {
		return 0, fmt.Errorf("upsert issue: %w", err)
	}
	if !s.allowOccurrence(fingerprint) {
		s.dropped.Add(1)
		return issueID, nil
	}
	if err := s.insertOccurrence(issueID, "error", payload, now); err != nil {
		return issueID, err
	}
	return issueID, nil
}

// RecordLog stores one Monolog record occurrence. The channel is lifted into
// its own column so the logs view can filter without touching payload JSON.
func (s *Store) RecordLog(projectKey, channel, level, message string, context map[string]any, environment string) (int64, error) {
	fp := ForLog(channel, level, message)
	now := time.Now().Unix()
	var issueID int64
	err := s.wdb.QueryRow(`INSERT INTO issues
		(project_key, fingerprint, type, title, exception_class, level, environment, channel, count, first_seen_at, last_seen_at)
		VALUES (?, ?, 'log', ?, NULL, ?, ?, ?, 1, ?, ?)
		ON CONFLICT(project_key, fingerprint) DO UPDATE SET
			count = count + 1, last_seen_at = excluded.last_seen_at,
			archived_at = 0
		RETURNING id`,
		projectKey, fp, truncate(message, 240), level, environment, channel, now, now).Scan(&issueID)
	if err != nil {
		return 0, fmt.Errorf("upsert issue: %w", err)
	}
	payload := map[string]any{"channel": channel, "context": context}
	if !s.allowOccurrence(fp) {
		s.dropped.Add(1)
		return issueID, nil
	}
	if err := s.insertOccurrence(issueID, "log", payload, now); err != nil {
		return issueID, err
	}
	return issueID, nil
}

func (s *Store) insertOccurrence(issueID int64, kind string, payload any, now int64) error {
	var raw string
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			raw = `{"error": "payload not serializable"}`
		} else {
			raw = string(b)
		}
	}
	_, err := s.wdb.Exec(`INSERT INTO occurrences (issue_id, type, payload, seen_at, user_id) VALUES (?, ?, ?, ?, ?)`,
		issueID, kind, truncate(raw, 32<<10), now, extractUserID(payload))
	if err != nil {
		return fmt.Errorf("insert occurrence: %w", err)
	}
	return nil
}

// The archive guard `archived_at = 0` sits on the dashboard's issue READS: the
// issue list, the open/total counts, the log level counts, "new since release"
// and the per-project overview counts. Retention already deleted an
// archived issue's occurrences, so it contributes to no chart, and leaving it in
// the counts while the list omitted it would be worse than either choice.
//
// It is written into each query rather than shared as a constant on purpose:
// these are Go RAW-STRING literals, so a concatenated const lands in the SQL as
// literal text rather than as a predicate — which is exactly how an earlier
// revision of this change broke the issue list without failing to compile.
//
// Deliberately NOT applied to project/org DISCOVERY (Projects, ProjectsInOrg),
// because a project whose issues are all archived must stay discoverable —
// otherwise archiving could silently drop it from /keys. Nor to the alert-rule
// reads, which evaluate their own recent-activity windows.

// IssueQuery selects issues for the UI: every zero-value field is a no-op
// filter, Status is "open", "resolved" or "all" (empty = all), Sort is
// "recent" (default, last_seen_at DESC) or "pain" (count DESC — recurring
// noise ranks above one-off noise), and BeforeID/BeforeCount form the
// matching keyset cursor for "older than" pagination.
type IssueQuery struct {
	Project, Type, Level, Env, Channel, Status, Q string
	// Projects selects several projects at once and takes precedence over
	// Project. It is how a multi-project screen asks one keyset cursor for a
	// merged list; an empty value keeps the single-project path unchanged.
	Projects []string
	SinceFirstSeen                                int64
	Sort                                          string
	BeforeID                                      int64
	BeforeCount                                   int64
	Limit                                         int
	// IncludeIgnored lists issues whose ignore-until stamp has not lapsed. The
	// default is to hide them: a mute an operator cannot see through the list
	// is only useful when the list is what flooding happens on.
	IncludeIgnored bool
}

func (s *Store) Issues(q IssueQuery) ([]Issue, error) {
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	cursor := `AND (? <= 0 OR id < ?)`
	order := `ORDER BY last_seen_at DESC, id DESC`
	cursorArgs := []any{q.BeforeID, q.BeforeID}
	if q.Sort == "pain" {
		cursor = `AND (? <= 0 OR (count < ? OR (count = ? AND id < ?)))`
		order = `ORDER BY count DESC, id DESC`
		cursorArgs = []any{q.BeforeCount, q.BeforeCount, q.BeforeCount, q.BeforeID}
	}
	// A project set binds one parameter per key; a single project keeps the
	// legacy predicate so its index plan and latency do not move (#33).
	projectPred, projectArgs := "(? = '' OR project_key = ?)", []any{q.Project, q.Project}
	if len(q.Projects) > 0 {
		projectPred, projectArgs = projectInClause("project_key", q.Projects)
	}
	// Search: FTS5 when the query holds a usable token, LIKE when it holds only
	// punctuation. The FTS branch is a rowid subquery over the external-content
	// index, so the title column itself is never scanned (R2-3).
	titlePred, titleArgs := "(? = '' OR title LIKE '%' || ? || '%')", []any{q.Q, q.Q}
	if match, ok := ftsMatchQuery(q.Q); ok {
		titlePred, titleArgs = "id IN (SELECT rowid FROM issues_fts WHERE issues_fts MATCH ?)", []any{match}
	}
	args := []any{}
	args = append(args, projectArgs...)
	args = append(args,
		q.Type, q.Type,
		q.Level, q.Level,
		q.Env, q.Env,
		q.Channel, q.Channel,
	)
	args = append(args, titleArgs...)
	args = append(args,
		q.Status,
		q.SinceFirstSeen, q.SinceFirstSeen,
	)
	// A merged duplicate is collapsed into its primary, and an issue muted
	// until a future stamp is filtered out while the mute holds. Both are read
	// filters: ingest keeps counting either way.
	if q.IncludeIgnored {
		args = append(args, 1)
	} else {
		args = append(args, 0)
	}
	args = append(args, time.Now().Unix())
	args = append(args, cursorArgs...)
	args = append(args, limit)
	rows, err := s.rdb.Query(`SELECT id, project_key, fingerprint, type, title, exception_class, level, environment, channel, count, first_seen_at, last_seen_at, resolved
		FROM issues
		WHERE `+projectPred+`
		  AND (? = '' OR type = ?)
		  AND (? = '' OR level = ?)
		  AND (? = '' OR environment = ?)
		  AND (? = '' OR channel = ?)
		  AND `+titlePred+`
		  AND (CASE ? WHEN 'open' THEN resolved = 0 WHEN 'resolved' THEN resolved = 1 ELSE 1 END)
		  AND archived_at = 0 AND (? <= 0 OR first_seen_at >= ?)
		  AND merged_into = 0
		  AND (? = 1 OR ignored_until = 0 OR ignored_until <= ?)
	`+cursor+`
		`+order+` LIMIT ?`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Issue
	for rows.Next() {
		var i Issue
		var first, last int64
		var exc, level, env, channel sql.NullString
		if err := rows.Scan(&i.ID, &i.ProjectKey, &i.Fingerprint, &i.Type, &i.Title, &exc, &level, &env, &channel, &i.Count, &first, &last, &i.Resolved); err != nil {
			return nil, err
		}
		i.ExceptionClass, i.Level, i.Environment, i.Channel = exc.String, level.String, env.String, channel.String
		i.FirstSeenAt, i.LastSeenAt = time.Unix(first, 0), time.Unix(last, 0)
		out = append(out, i)
	}
	return out, rows.Err()
}

// Projects lists every project key that has ever been seen on either table.
func (s *Store) Projects() ([]string, error) {
	rows, err := s.rdb.Query(`SELECT DISTINCT project_key FROM (
		SELECT project_key FROM issues
		UNION ALL
		SELECT project_key FROM profiles
	) ORDER BY project_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Environments lists distinct non-empty environments for the filter dropdown.
func (s *Store) Environments(project string) ([]string, error) {
	rows, err := s.rdb.Query(`SELECT DISTINCT environment FROM issues
		WHERE environment IS NOT NULL AND environment <> '' AND (? = '' OR project_key = ?)
		ORDER BY environment LIMIT 20`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Issue(id int64) (*Issue, error) {
	var i Issue
	var first, last int64
	var exc, level, env, channel sql.NullString
	err := s.rdb.QueryRow(`SELECT id, project_key, fingerprint, type, title, exception_class, level, environment, channel, count, first_seen_at, last_seen_at, resolved
		FROM issues WHERE id = ?`, id).
		Scan(&i.ID, &i.ProjectKey, &i.Fingerprint, &i.Type, &i.Title, &exc, &level, &env, &channel, &i.Count, &first, &last, &i.Resolved)
	if err != nil {
		return nil, err
	}
	i.ExceptionClass, i.Level, i.Environment, i.Channel = exc.String, level.String, env.String, channel.String
	i.FirstSeenAt, i.LastSeenAt = time.Unix(first, 0), time.Unix(last, 0)
	return &i, nil
}

func (s *Store) Occurrences(issueID int64, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.rdb.Query(`SELECT payload, seen_at FROM occurrences WHERE issue_id = ? ORDER BY seen_at DESC, id DESC LIMIT ?`, issueID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw sql.NullString
		var seen int64
		if err := rows.Scan(&raw, &seen); err != nil {
			return nil, err
		}
		entry := map[string]any{"seen_at": time.Unix(seen, 0).UTC().Format(time.RFC3339)}
		if raw.Valid && raw.String != "" {
			var payload any
			if json.Unmarshal([]byte(raw.String), &payload) == nil {
				entry["payload"] = payload
			}
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// SetResolvedAt resolves an issue with an explicit resolution stamp —
// the regression rule compares last_seen_at > resolved_at, and tooling
// (plus tests) needs deterministic control over that boundary.
func (s *Store) SetResolvedAt(id int64, at int64) error {
	_, err := s.wdb.Exec(`UPDATE issues SET resolved = 1, resolved_at = ? WHERE id = ?`, at, id)
	return err
}

func (s *Store) SetResolved(id int64, resolved bool) error {
	stamp := 0
	if resolved {
		stamp = 1
	}
	_, err := s.wdb.Exec(`UPDATE issues SET resolved = ?, resolved_at = CASE WHEN ? = 1 THEN CAST(strftime('%s','now') AS INTEGER) ELSE 0 END WHERE id = ?`, resolved, stamp, id)
	return err
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// StoreStats is the dashboard health strip for the store itself.
type StoreStats struct {
	Issues             int64
	Occurrences        int64
	Profiles           int64
	DBBytes            int64
	DroppedOccurrences int64
}

// Stats reads table counts and the physical DB size. Counts run on the
// reader pool; a growing occurrences COUNT is itself the signal to surface.
func (s *Store) Stats() (StoreStats, error) {
	var out StoreStats
	out.DroppedOccurrences = s.dropped.Load()
	if err := s.rdb.QueryRow(`SELECT COUNT(*) FROM issues`).Scan(&out.Issues); err != nil {
		return out, err
	}
	if err := s.rdb.QueryRow(`SELECT COUNT(*) FROM occurrences`).Scan(&out.Occurrences); err != nil {
		return out, err
	}
	if err := s.rdb.QueryRow(`SELECT COUNT(*) FROM profiles`).Scan(&out.Profiles); err != nil {
		return out, err
	}
	var pages, pageSize int64
	if err := s.rdb.QueryRow(`PRAGMA page_count`).Scan(&pages); err == nil {
		if err2 := s.rdb.QueryRow(`PRAGMA page_size`).Scan(&pageSize); err2 == nil {
			out.DBBytes = pages * pageSize
		}
	}
	return out, nil
}
