package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The weekly digest. One org-scoped settings row, one run row per ISO week, and
// one aggregator that reads only the org's own projects. The run row is the
// idempotency guarantee: a week that sent once can never send again, even after a
// restart or a crash mid-send (the lease goes stale and is reclaimed).

// DigestSettings is one org's weekly schedule.
type DigestSettings struct {
	OrgID      int64
	OrgName    string
	OrgSlug    string
	Enabled    bool
	ChannelID  int64
	Recipients string // comma-separated override; empty = the channel's own To list
	Weekday    int    // 0 = Sunday .. 6 = Saturday, in UTC
	HourUTC    int    // 0..23
	UpdatedAt  time.Time
}

// DigestRun is the delivery state of one org for one ISO week.
type DigestRun struct {
	ID        int64
	OrgID     int64
	ISOWeek   string
	Status    string
	Attempts  int
	Detail    string
	UpdatedAt time.Time
	SentAt    time.Time
}

// Digest statuses.
const (
	DigestSending = "sending"
	DigestSent    = "sent"
	DigestFailed  = "failed"
)

// DigestProject is one project's line in the digest.
type DigestProject struct {
	Key      string
	Errors   int64
	Logs     int64
	Requests int64
	Open     int64
	Quiet    bool
}

// DigestIssue is one row of the top-issues table.
type DigestIssue struct {
	ID      int64
	Project string
	Title   string
	Level   string
	Count   int64
}

// DigestJourney is one row of the slowest-journeys table.
type DigestJourney struct {
	Project string
	Pattern string
	Hops    int64
	P95Ms   float64
}

// DigestMiss is one missed scheduled run.
type DigestMiss struct {
	Project string
	Name    string
	Kind    string
}

// DigestRelease is one release shipped inside the window.
type DigestRelease struct {
	Project  string
	Version  string
	CrashFree string
	At       time.Time
}

// WeeklyDigest is the whole rendered payload for one org and one week.
type WeeklyDigest struct {
	OrgID   int64
	OrgName string
	From    time.Time
	To      time.Time

	Errors      int64
	PriorErrors int64
	OpenIssues  int64
	NewIssues   int64
	MissedJobs  int64
	Releases    int64
	SlowestP95  float64
	Requests    int64

	Resolved []ResolvedIssue
	Projects []DigestProject
	TopIssues []DigestIssue
	Journeys  []DigestJourney
	Missed    []DigestMiss
	Shipped   []DigestRelease

	// Quiet is true when no project in the org produced a single event this week.
	// The renderer must say so instead of printing an empty shell.
	Quiet bool
}

// ResolvedIssue is one closed issue with its latest resolution note.
type ResolvedIssue struct {
	ID         int64
	Project    string
	Title      string
	Note       string
	ResolvedAt time.Time
}

// Settings validation bounds.
const (
	digestMaxRecipients = 20
	digestMaxProjects   = 200
)

// OrgDigestSettings reads one org's schedule; an absent row is a disabled
// schedule with the documented defaults.
func (s *Store) OrgDigestSettings(orgID int64) (DigestSettings, error) {
	d := DigestSettings{OrgID: orgID, Weekday: 1, HourUTC: 8}
	var enabled int64
	var updated int64
	err := s.rdb.QueryRow(`SELECT d.enabled, d.channel_id, d.recipients, d.weekday, d.hour_utc, d.updated_at, o.name, o.slug
		FROM org_digest_settings d JOIN orgs o ON o.id = d.org_id
		WHERE d.org_id = ?`, orgID).Scan(&enabled, &d.ChannelID, &d.Recipients, &d.Weekday, &d.HourUTC, &updated, &d.OrgName, &d.OrgSlug)
	if err == sql.ErrNoRows {
		o, oerr := s.OrgByID(orgID)
		if oerr == nil {
			d.OrgName, d.OrgSlug = o.Name, o.Slug
		}
		return d, nil
	}
	if err != nil {
		return d, err
	}
	d.Enabled = enabled == 1
	d.UpdatedAt = time.Unix(updated, 0)
	return d, nil
}

// SaveOrgDigestSettings upserts one org's schedule after validating every field.
// An enabled schedule must name an email channel of the SAME org: a digest going
// to a webhook, or to another tenant's relay, is noise at best.
func (s *Store) SaveOrgDigestSettings(d DigestSettings) error {
	if d.Weekday < 0 || d.Weekday > 6 {
		return fmt.Errorf("weekday must be 0..6")
	}
	if d.HourUTC < 0 || d.HourUTC > 23 {
		return fmt.Errorf("hour must be 0..23")
	}
	recipients, err := ValidateRecipients(d.Recipients)
	if err != nil {
		return err
	}
	if d.Enabled {
		ch, cerr := s.AlertChannel(d.OrgID, d.ChannelID)
		if cerr == sql.ErrNoRows {
			return fmt.Errorf("email channel %d does not belong to this org", d.ChannelID)
		}
		if cerr != nil {
			return cerr
		}
		if ch.Type != "email" {
			return fmt.Errorf("channel %q is a %s channel, not an email channel", ch.Name, ch.Type)
		}
	}
	_, err = s.wdb.Exec(`INSERT INTO org_digest_settings
		(org_id, enabled, channel_id, recipients, weekday, hour_utc, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(org_id) DO UPDATE SET enabled = excluded.enabled, channel_id = excluded.channel_id,
			recipients = excluded.recipients, weekday = excluded.weekday, hour_utc = excluded.hour_utc,
			updated_at = excluded.updated_at`,
		d.OrgID, boolInt(d.Enabled), d.ChannelID, recipients, d.Weekday, d.HourUTC, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("save digest settings: %w", err)
	}
	return nil
}

// ValidateRecipients normalizes a comma-separated override list and refuses
// header injection: a newline in a recipient is an SMTP header break.
func ValidateRecipients(raw string) (string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		addr := strings.TrimSpace(part)
		if addr == "" {
			continue
		}
		if strings.ContainsAny(addr, "\r\n") {
			return "", fmt.Errorf("recipient must not contain a line break")
		}
		if at := strings.IndexByte(addr, '@'); at <= 0 || at != strings.LastIndexByte(addr, '@') || at == len(addr)-1 {
			return "", fmt.Errorf("recipient %q is not an email address", addr)
		}
		if len(addr) > 254 {
			return "", fmt.Errorf("recipient %q is too long", addr)
		}
		out = append(out, addr)
	}
	if len(out) > digestMaxRecipients {
		return "", fmt.Errorf("at most %d recipients", digestMaxRecipients)
	}
	return strings.Join(out, ", "), nil
}

// EnabledOrgDigestSettings lists every enabled schedule with its org identity.
func (s *Store) EnabledOrgDigestSettings() ([]DigestSettings, error) {
	rows, err := s.rdb.Query(`SELECT d.org_id, d.enabled, d.channel_id, d.recipients, d.weekday, d.hour_utc,
			d.updated_at, o.name, o.slug
		FROM org_digest_settings d JOIN orgs o ON o.id = d.org_id
		WHERE d.enabled = 1 ORDER BY d.org_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigestSettings
	for rows.Next() {
		var d DigestSettings
		var enabled int64
		var updated int64
		if err := rows.Scan(&d.OrgID, &enabled, &d.ChannelID, &d.Recipients, &d.Weekday, &d.HourUTC, &updated, &d.OrgName, &d.OrgSlug); err != nil {
			return nil, err
		}
		d.Enabled = enabled == 1
		d.UpdatedAt = time.Unix(updated, 0)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClaimDigestRun is the lease. It succeeds when the week has no row yet, when the
// last attempt failed and attempts remain, or when a send started long enough ago
// that its process must be gone. A 'sent' row is never claimed again.
func (s *Store) ClaimDigestRun(orgID int64, isoWeek string, now time.Time, maxAttempts int, staleAfter time.Duration) (bool, error) {
	if maxAttempts <= 0 {
		maxAttempts = 3
	}
	if staleAfter <= 0 {
		staleAfter = 5 * time.Minute
	}
	staleCutoff := now.Add(-staleAfter).Unix()
	res, err := s.wdb.Exec(`INSERT INTO digest_runs (org_id, iso_week, status, attempts, detail, updated_at)
		VALUES (?, ?, 'sending', 1, '', ?)
		ON CONFLICT(org_id, iso_week) DO UPDATE SET
			status = 'sending', attempts = digest_runs.attempts + 1, updated_at = excluded.updated_at
		WHERE (digest_runs.status = 'failed' AND digest_runs.attempts < ?)
		   OR (digest_runs.status = 'sending' AND digest_runs.updated_at < ?)`,
		orgID, isoWeek, now.Unix(), maxAttempts, staleCutoff)
	if err != nil {
		return false, fmt.Errorf("claim digest run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// FinishDigestRun records the outcome of one attempt.
func (s *Store) FinishDigestRun(orgID int64, isoWeek, status, detail string, now time.Time) error {
	sent := int64(0)
	if status == DigestSent {
		sent = now.Unix()
	}
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, err := s.wdb.Exec(`UPDATE digest_runs SET status = ?, detail = ?, updated_at = ?, sent_at = ?
		WHERE org_id = ? AND iso_week = ?`, status, detail, now.Unix(), sent, orgID, isoWeek)
	if err != nil {
		return fmt.Errorf("finish digest run: %w", err)
	}
	return nil
}

// DigestRun reads one week's state, or nil when the week has no row yet.
func (s *Store) DigestRun(orgID int64, isoWeek string) (*DigestRun, error) {
	var d DigestRun
	var updated, sent int64
	err := s.rdb.QueryRow(`SELECT id, org_id, iso_week, status, attempts, detail, updated_at, sent_at
		FROM digest_runs WHERE org_id = ? AND iso_week = ?`, orgID, isoWeek).
		Scan(&d.ID, &d.OrgID, &d.ISOWeek, &d.Status, &d.Attempts, &d.Detail, &updated, &sent)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d.UpdatedAt, d.SentAt = time.Unix(updated, 0), time.Unix(sent, 0)
	return &d, nil
}

// DigestRuns lists an org's recent weeks, newest first.
func (s *Store) DigestRuns(orgID int64, limit int) ([]DigestRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 12
	}
	rows, err := s.rdb.Query(`SELECT id, org_id, iso_week, status, attempts, detail, updated_at, sent_at
		FROM digest_runs WHERE org_id = ? ORDER BY iso_week DESC LIMIT ?`, orgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigestRun
	for rows.Next() {
		var d DigestRun
		var updated, sent int64
		if err := rows.Scan(&d.ID, &d.OrgID, &d.ISOWeek, &d.Status, &d.Attempts, &d.Detail, &updated, &sent); err != nil {
			return nil, err
		}
		d.UpdatedAt, d.SentAt = time.Unix(updated, 0), time.Unix(sent, 0)
		out = append(out, d)
	}
	return out, rows.Err()
}

// PruneDigestRuns deletes finished weeks before the cutoff, always keeping the
// current ISO week so the running week's lease survives retention.
func (s *Store) PruneDigestRuns(currentWeek string, cutoff int64, chunk int) (int64, error) {
	if chunk <= 0 {
		chunk = 500
	}
	var total int64
	for {
		res, err := s.wdb.Exec(`DELETE FROM digest_runs WHERE id IN (
			SELECT id FROM digest_runs WHERE iso_week <> ? AND updated_at < ? LIMIT ?)`, currentWeek, cutoff, chunk)
		if err != nil {
			return total, fmt.Errorf("prune digest runs: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, err
		}
		total += n
		if n < int64(chunk) {
			return total, nil
		}
	}
}

// ISOWeekKey formats the week key used by the lease, e.g. 2026-W50.
func ISOWeekKey(t time.Time) string {
	y, w := t.UTC().ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w)
}

// BuildWeeklyDigest aggregates one org's trailing week against the week before.
// Every read is bounded to the org's own projects, so a digest can never carry
// another tenant's key, title or count.
func (s *Store) BuildWeeklyDigest(orgID int64, end time.Time) (WeeklyDigest, error) {
	end = end.UTC()
	from := end.Add(-7 * 24 * time.Hour)
	prior := from.Add(-7 * 24 * time.Hour)
	dg := WeeklyDigest{OrgID: orgID, From: from, To: end}
	dgas, err := s.OrgDigestSettings(orgID)
	if err != nil {
		return dg, err
	}
	dg.OrgName = dgas.OrgName
	projects, err := s.ProjectsInOrg(orgID)
	if err != nil {
		return dg, err
	}
	if len(projects) > digestMaxProjects {
		projects = projects[:digestMaxProjects]
	}
	if len(projects) == 0 {
		dg.Quiet = true
		return dg, nil
	}
	resolved, rerr := s.ResolvedIssuesSince(orgID, from.Unix(), 5)
	if rerr != nil {
		return dg, rerr
	}
	dg.Resolved = resolved
	clause, args := projectClause(projects)

	counts := func(typ string, start, stop time.Time) (map[string]int64, error) {
		q := append([]any{start.Unix(), stop.Unix()}, args...)
		q = append(q, typ)
		rows, err := s.rdb.Query(`SELECT i.project_key, COUNT(*) FROM occurrences o JOIN issues i ON i.id = o.issue_id
			WHERE o.seen_at >= ? AND o.seen_at < ?`+clause+` AND i.type = ?
			GROUP BY i.project_key`, q...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]int64{}
		for rows.Next() {
			var k string
			var n int64
			if err := rows.Scan(&k, &n); err != nil {
				return nil, err
			}
			out[k] = n
		}
		return out, rows.Err()
	}

	errNow, err := counts("error", from, end)
	if err != nil {
		return dg, err
	}
	logNow, err := counts("log", from, end)
	if err != nil {
		return dg, err
	}
	errPrior, err := counts("error", prior, from)
	if err != nil {
		return dg, err
	}

	profiles, err := s.digestProfileCounts(projects, from, end)
	if err != nil {
		return dg, err
	}
	open, err := s.digestOpenIssues(projects)
	if err != nil {
		return dg, err
	}
	fresh, err := s.digestNewIssues(projects, from, end)
	if err != nil {
		return dg, err
	}

	dg.Projects = make([]DigestProject, 0, len(projects))
	for _, key := range projects {
		p := DigestProject{Key: key, Errors: errNow[key], Logs: logNow[key], Requests: profiles[key], Open: open[key]}
		p.Quiet = p.Errors == 0 && p.Logs == 0 && p.Requests == 0
		dg.Projects = append(dg.Projects, p)
		dg.Errors += p.Errors
		dg.OpenIssues += p.Open
		dg.Requests += p.Requests
		if p.Quiet {
			continue
		}
	}
	for _, n := range errPrior {
		dg.PriorErrors += n
	}
	for _, n := range fresh {
		dg.NewIssues += n
	}
	dg.Quiet = dg.Errors == 0 && dg.Requests == 0

	if top, err := s.digestTopIssues(projects, 5); err != nil {
		return dg, err
	} else {
		dg.TopIssues = top
	}
	if rows, err := s.MissedJobs(projects); err != nil {
		return dg, err
	} else {
		dg.MissedJobs = int64(len(rows))
		for i, m := range rows {
			if i >= 5 {
				break
			}
			dg.Missed = append(dg.Missed, DigestMiss{Project: m.ProjectKey, Name: m.Name, Kind: m.Kind})
		}
	}
	if journeys, err := s.digestJourneys(projects, 5); err != nil {
		return dg, err
	} else {
		dg.Journeys = journeys
		for _, j := range journeys {
			if j.P95Ms > dg.SlowestP95 {
				dg.SlowestP95 = j.P95Ms
			}
		}
	}
	for _, key := range projects {
		hl, err := s.ReleasesWithHealth(key, 10)
		if err != nil {
			return dg, err
		}
		for _, r := range hl {
			if r.At.Before(from) || !r.At.Before(end) {
				continue
			}
			dg.Releases++
			dg.Shipped = append(dg.Shipped, DigestRelease{Project: r.ProjectKey, Version: r.Version, CrashFree: r.CrashFree, At: r.At})
		}
	}
	sort.SliceStable(dg.Shipped, func(i, j int) bool { return dg.Shipped[i].At.After(dg.Shipped[j].At) })
	if len(dg.Shipped) > 5 {
		dg.Shipped = dg.Shipped[:5]
	}
	return dg, nil
}

func (s *Store) digestProfileCounts(projects []string, start, stop time.Time) (map[string]int64, error) {
	clause, args := projectClause(projects)
	q := append([]any{start.Unix(), stop.Unix()}, args...)
	rows, err := s.rdb.Query(`SELECT project_key, COUNT(*) FROM profiles
		WHERE created_at >= ? AND created_at < ?`+clause+` GROUP BY project_key`, q...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func (s *Store) digestOpenIssues(projects []string) (map[string]int64, error) {
	clause, args := projectClause(projects)
	rows, err := s.rdb.Query(`SELECT project_key, COUNT(*) FROM issues
		WHERE resolved = 0 AND archived_at = 0 AND merged_into = 0`+clause+` GROUP BY project_key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func (s *Store) digestNewIssues(projects []string, start, stop time.Time) (map[string]int64, error) {
	clause, args := projectClause(projects)
	q := append([]any{start.Unix(), stop.Unix()}, args...)
	rows, err := s.rdb.Query(`SELECT project_key, COUNT(*) FROM issues
		WHERE first_seen_at >= ? AND first_seen_at < ? AND archived_at = 0 AND merged_into = 0`+clause+`
		GROUP BY project_key`, q...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var n int64
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func (s *Store) digestTopIssues(projects []string, limit int) ([]DigestIssue, error) {
	clause, args := projectClause(projects)
	q := append([]any{}, args...)
	q = append(q, limit)
	rows, err := s.rdb.Query(`SELECT id, project_key, title, COALESCE(level, ''), count FROM issues
		WHERE archived_at = 0 AND merged_into = 0`+clause+`
		ORDER BY count DESC, last_seen_at DESC LIMIT ?`, q...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DigestIssue
	for rows.Next() {
		var d DigestIssue
		if err := rows.Scan(&d.ID, &d.Project, &d.Title, &d.Level, &d.Count); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) digestJourneys(projects []string, limit int) ([]DigestJourney, error) {
	var out []DigestJourney
	for _, key := range projects {
		rows, err := s.Journeys(key, "", limit)
		if err != nil {
			return nil, err
		}
		for _, j := range rows {
			out = append(out, DigestJourney{Project: key, Pattern: j.PatternKey, Hops: j.HopCount, P95Ms: j.P95Ms})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].P95Ms > out[j].P95Ms })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
