package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Alert configuration lives in SQLite, scoped by org, so a client manages its own
// channels and rules without a hand-edited JSON file on the server. The vendor
// fields of a channel live in config_json: adding a field to a channel type is a
// JSON change, never a migration.

var (
	// ErrAlertChannelInUse refuses deleting a channel a rule still references. The
	// alternative — silently detaching it — would disarm a rule the operator never
	// touched, and a missing alert is the failure nobody notices.
	ErrAlertChannelInUse = errors.New("alert channel is still used by a rule")
	// ErrAlertForeignRef refuses a rule that names a project or channel outside its
	// own org.
	ErrAlertForeignRef = errors.New("alert rule references another org's project or channel")
)

// AlertChannelTypes is the closed set a channel may name.
var AlertChannelTypes = []string{"discord", "email", "slack", "telegram", "webhook"}

// AlertRuleTypes is the closed set a rule may name. The five shipped ids keep
// their hyphenated spelling because operator configs already reference them.
var AlertRuleTypes = []string{
	"new-issue", "regression", "count-window", "p95-latency", "heartbeat",
	"missed_run", "query_slow", "span_unreported", "release_regression",
}

func validAlertChannelType(t string) bool {
	for _, v := range AlertChannelTypes {
		if v == t {
			return true
		}
	}
	return false
}

func validAlertRuleType(t string) bool {
	for _, v := range AlertRuleTypes {
		if v == t {
			return true
		}
	}
	return false
}

// AlertChannel is one org-scoped delivery target.
type AlertChannel struct {
	ID           int64
	OrgID        int64
	Name         string
	Type         string
	ConfigJSON   string
	HourlyCap    int
	DailyCeiling int
	Enabled      bool
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// AlertRule is one org-scoped trigger.
type AlertRule struct {
	ID              int64
	OrgID           int64
	Name            string
	Type            string
	ProjectsJSON    string
	ChannelIDsJSON  string
	ParamsJSON      string
	CooldownMinutes int
	MutedUntil      int64
	Enabled         bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// AlertDelivery is one row of delivery history. It is a read model over
// alerts_log, the same ledger the cooldown and the channel caps read, so there is
// one prune path and one source of truth.
type AlertDelivery struct {
	ID          int64
	OrgID       int64
	Channel     string
	ChannelName string
	Rule        string
	RuleName    string
	TargetKey   string
	Status      string
	Detail      string
	SentAt      time.Time
}

// Delivery statuses. Only StatusSent starts a cooldown or burns a channel cap.
const (
	AlertStatusSent       = "sent"
	AlertStatusSuppressed = "suppressed"
	AlertStatusFailed     = "failed"
)

const alertChannelColumns = `id, org_id, name, type, config_json, hourly_cap, daily_ceiling, enabled, created_at, updated_at`

func scanAlertChannel(row interface{ Scan(...any) error }) (*AlertChannel, error) {
	var c AlertChannel
	var enabled int64
	var created, updated int64
	if err := row.Scan(&c.ID, &c.OrgID, &c.Name, &c.Type, &c.ConfigJSON, &c.HourlyCap, &c.DailyCeiling, &enabled, &created, &updated); err != nil {
		return nil, err
	}
	c.Enabled = enabled == 1
	c.CreatedAt, c.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return &c, nil
}

// ListAlertChannels lists one org's channels by name.
func (s *Store) ListAlertChannels(orgID int64) ([]AlertChannel, error) {
	rows, err := s.rdb.Query(`SELECT `+alertChannelColumns+` FROM alert_channels
		WHERE org_id = ? ORDER BY name, id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertChannel
	for rows.Next() {
		c, err := scanAlertChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// AlertChannel reads one channel, org-scoped. A foreign id is sql.ErrNoRows, which
// the web layer turns into a 404 rather than a 403.
func (s *Store) AlertChannel(orgID, id int64) (*AlertChannel, error) {
	return scanAlertChannel(s.rdb.QueryRow(`SELECT `+alertChannelColumns+` FROM alert_channels WHERE org_id = ? AND id = ?`, orgID, id))
}

// UpsertAlertChannel inserts when ID is zero, updates otherwise. The update is
// org-scoped, so a forged id can never edit another tenant's channel.
func (s *Store) UpsertAlertChannel(c AlertChannel) (int64, error) {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		return 0, fmt.Errorf("alert channel name required")
	}
	if !validAlertChannelType(c.Type) {
		return 0, fmt.Errorf("unknown alert channel type %q", c.Type)
	}
	if strings.TrimSpace(c.ConfigJSON) == "" {
		c.ConfigJSON = "{}"
	}
	now := time.Now().Unix()
	if c.OrgID == 0 {
		c.OrgID = DefaultOrgID
	}
	if c.ID == 0 {
		res, err := s.wdb.Exec(`INSERT INTO alert_channels
			(org_id, name, type, config_json, hourly_cap, daily_ceiling, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.OrgID, c.Name, c.Type, c.ConfigJSON, c.HourlyCap, c.DailyCeiling, boolInt(c.Enabled), now, now)
		if err != nil {
			return 0, fmt.Errorf("create alert channel: %w", err)
		}
		return res.LastInsertId()
	}
	if _, err := s.wdb.Exec(`UPDATE alert_channels SET name = ?, type = ?, config_json = ?,
		hourly_cap = ?, daily_ceiling = ?, enabled = ?, updated_at = ?
		WHERE org_id = ? AND id = ?`,
		c.Name, c.Type, c.ConfigJSON, c.HourlyCap, c.DailyCeiling, boolInt(c.Enabled), now, c.OrgID, c.ID); err != nil {
		return 0, fmt.Errorf("update alert channel: %w", err)
	}
	return c.ID, nil
}

// DeleteAlertChannel removes one channel, refusing while a rule still names it.
func (s *Store) DeleteAlertChannel(orgID, id int64) error {
	rules, err := s.ListAlertRules(orgID)
	if err != nil {
		return err
	}
	for _, r := range rules {
		for _, ref := range alertRuleChannelIDs(r) {
			if ref == id {
				return fmt.Errorf("%w: rule %q", ErrAlertChannelInUse, r.Name)
			}
		}
	}
	if _, err := s.wdb.Exec(`DELETE FROM alert_channels WHERE org_id = ? AND id = ?`, orgID, id); err != nil {
		return fmt.Errorf("delete alert channel: %w", err)
	}
	return nil
}

const alertRuleColumns = `id, org_id, name, type, projects_json, channel_ids_json, params_json,
	cooldown_minutes, muted_until, enabled, created_at, updated_at`

func scanAlertRule(row interface{ Scan(...any) error }) (*AlertRule, error) {
	var r AlertRule
	var enabled int64
	var created, updated int64
	if err := row.Scan(&r.ID, &r.OrgID, &r.Name, &r.Type, &r.ProjectsJSON, &r.ChannelIDsJSON, &r.ParamsJSON,
		&r.CooldownMinutes, &r.MutedUntil, &enabled, &created, &updated); err != nil {
		return nil, err
	}
	r.Enabled = enabled == 1
	r.CreatedAt, r.UpdatedAt = time.Unix(created, 0), time.Unix(updated, 0)
	return &r, nil
}

// ListAlertRules lists one org's rules by name.
func (s *Store) ListAlertRules(orgID int64) ([]AlertRule, error) {
	rows, err := s.rdb.Query(`SELECT `+alertRuleColumns+` FROM alert_rules
		WHERE org_id = ? ORDER BY name, id`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertRule
	for rows.Next() {
		r, err := scanAlertRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// AlertRule reads one rule, org-scoped.
func (s *Store) AlertRule(orgID, id int64) (*AlertRule, error) {
	return scanAlertRule(s.rdb.QueryRow(`SELECT `+alertRuleColumns+` FROM alert_rules WHERE org_id = ? AND id = ?`, orgID, id))
}

// UpsertAlertRule inserts when ID is zero, updates otherwise, and refuses any
// project or channel that does not belong to the same org. Cross-tenant reference
// is the one mistake the schema cannot catch, so it is checked here.
func (s *Store) UpsertAlertRule(r AlertRule) (int64, error) {
	r.Name = strings.TrimSpace(r.Name)
	if r.Name == "" {
		return 0, fmt.Errorf("alert rule name required")
	}
	if !validAlertRuleType(r.Type) {
		return 0, fmt.Errorf("unknown alert rule type %q", r.Type)
	}
	if r.OrgID == 0 {
		r.OrgID = DefaultOrgID
	}
	if strings.TrimSpace(r.ProjectsJSON) == "" {
		r.ProjectsJSON = "[]"
	}
	if strings.TrimSpace(r.ChannelIDsJSON) == "" {
		r.ChannelIDsJSON = "[]"
	}
	if strings.TrimSpace(r.ParamsJSON) == "" {
		r.ParamsJSON = "{}"
	}
	keys, err := s.ProjectsInOrg(r.OrgID)
	if err != nil {
		return 0, err
	}
	owned := make(map[string]bool, len(keys))
	for _, k := range keys {
		owned[k] = true
	}
	// A key that exists somewhere but not here is another tenant's. A key nobody
	// has reported yet is allowed: a config may legitimately name a project that
	// starts sending next week, and the dispatcher simply finds nothing for it.
	// "Known" is the union the scope readers use: the projects table (a producer
	// can be registered before it sends) plus any key seen in an event table (a
	// log-only producer never gets a projects row).
	known, err := s.Projects()
	if err != nil {
		return 0, err
	}
	exists := make(map[string]bool, len(known)+len(keys))
	for _, k := range known {
		exists[k] = true
	}
	registered, err := s.ListProjects()
	if err != nil {
		return 0, err
	}
	for _, p := range registered {
		exists[p.Key] = true
	}
	for _, p := range alertRuleProjects(r) {
		if exists[p] && !owned[p] {
			return 0, fmt.Errorf("%w: project %q", ErrAlertForeignRef, p)
		}
	}
	for _, chID := range alertRuleChannelIDs(r) {
		if _, err := s.AlertChannel(r.OrgID, chID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return 0, fmt.Errorf("%w: channel %d", ErrAlertForeignRef, chID)
			}
			return 0, err
		}
	}
	if r.CooldownMinutes < 0 {
		return 0, fmt.Errorf("cooldown_minutes must not be negative")
	}
	now := time.Now().Unix()
	if r.ID == 0 {
		res, err := s.wdb.Exec(`INSERT INTO alert_rules
			(org_id, name, type, projects_json, channel_ids_json, params_json, cooldown_minutes, muted_until, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.OrgID, r.Name, r.Type, r.ProjectsJSON, r.ChannelIDsJSON, r.ParamsJSON, r.CooldownMinutes, r.MutedUntil, boolInt(r.Enabled), now, now)
		if err != nil {
			return 0, fmt.Errorf("create alert rule: %w", err)
		}
		return res.LastInsertId()
	}
	if _, err := s.wdb.Exec(`UPDATE alert_rules SET name = ?, type = ?, projects_json = ?, channel_ids_json = ?,
		params_json = ?, cooldown_minutes = ?, enabled = ?, updated_at = ?
		WHERE org_id = ? AND id = ?`,
		r.Name, r.Type, r.ProjectsJSON, r.ChannelIDsJSON, r.ParamsJSON, r.CooldownMinutes, boolInt(r.Enabled), now, r.OrgID, r.ID); err != nil {
		return 0, fmt.Errorf("update alert rule: %w", err)
	}
	return r.ID, nil
}

// SetAlertRuleMutedUntil silences one rule until a unix stamp; 0 unmutes.
func (s *Store) SetAlertRuleMutedUntil(orgID, id, until int64) error {
	if _, err := s.wdb.Exec(`UPDATE alert_rules SET muted_until = ?, updated_at = ? WHERE org_id = ? AND id = ?`,
		until, time.Now().Unix(), orgID, id); err != nil {
		return fmt.Errorf("mute alert rule: %w", err)
	}
	return nil
}

// DeleteAlertRule removes one rule and its mute state.
func (s *Store) DeleteAlertRule(orgID, id int64) error {
	if _, err := s.wdb.Exec(`DELETE FROM alert_rules WHERE org_id = ? AND id = ?`, orgID, id); err != nil {
		return fmt.Errorf("delete alert rule: %w", err)
	}
	return nil
}

// AllEnabledAlertConfigs returns every enabled channel and rule across every org.
// The dispatcher reads it each tick, so a change in the UI lands on the next tick
// with no reload path to forget.
func (s *Store) AllEnabledAlertConfigs() ([]AlertChannel, []AlertRule, error) {
	chRows, err := s.rdb.Query(`SELECT ` + alertChannelColumns + ` FROM alert_channels WHERE enabled = 1 ORDER BY org_id, name`)
	if err != nil {
		return nil, nil, err
	}
	var channels []AlertChannel
	for chRows.Next() {
		c, err := scanAlertChannel(chRows)
		if err != nil {
			chRows.Close()
			return nil, nil, err
		}
		channels = append(channels, *c)
	}
	if err := chRows.Err(); err != nil {
		chRows.Close()
		return nil, nil, err
	}
	chRows.Close()

	rRows, err := s.rdb.Query(`SELECT ` + alertRuleColumns + ` FROM alert_rules WHERE enabled = 1 ORDER BY org_id, name`)
	if err != nil {
		return nil, nil, err
	}
	defer rRows.Close()
	var rules []AlertRule
	for rRows.Next() {
		r, err := scanAlertRule(rRows)
		if err != nil {
			return nil, nil, err
		}
		rules = append(rules, *r)
	}
	return channels, rules, rRows.Err()
}

// AlertConfigRows counts every channel and rule row in the instance, enabled or
// not. The -alerts-config seed uses it: a DB that already holds an operator's
// configuration must never be seeded over, even if that operator disabled a row.
func (s *Store) AlertConfigRows() (int, error) {
	var n int
	err := s.rdb.QueryRow(`SELECT (SELECT COUNT(*) FROM alert_channels) + (SELECT COUNT(*) FROM alert_rules)`).Scan(&n)
	return n, err
}

// RecordAlertDelivery appends one history row. A 'sent' row also starts the
// cooldown and counts toward the channel caps; a 'failed' or 'suppressed' row
// does neither, which is what lets a failure retry and a mute stay silent.
func (s *Store) RecordAlertDelivery(d AlertDelivery) error {
	if d.Status == "" {
		d.Status = AlertStatusSent
	}
	if d.OrgID == 0 {
		d.OrgID = DefaultOrgID
	}
	if d.SentAt.IsZero() {
		d.SentAt = time.Now()
	}
	_, err := s.wdb.Exec(`INSERT INTO alerts_log
		(channel, rule, target_key, sent_at, org_id, status, detail, channel_name, rule_name)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.Channel, d.Rule, d.TargetKey, d.SentAt.Unix(), d.OrgID, d.Status, d.Detail, d.ChannelName, d.RuleName)
	return err
}

// LastAlertRecorded returns the newest row for (rule, target) of ANY status. It
// gates the suppressed and failed writes so a muted rule, or a broken channel,
// cannot write one row per tick.
func (s *Store) LastAlertRecorded(rule, targetKey string) (int64, error) {
	var n int64
	err := s.rdb.QueryRow(`SELECT COALESCE(MAX(sent_at), 0) FROM alerts_log WHERE rule = ? AND target_key = ?`,
		rule, targetKey).Scan(&n)
	return n, err
}

// AlertDeliveries lists one org's history, newest first.
func (s *Store) AlertDeliveries(orgID int64, limit int) ([]AlertDelivery, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.rdb.Query(`SELECT id, org_id, channel, channel_name, rule, rule_name, target_key, status, detail, sent_at
		FROM alerts_log WHERE org_id = ? ORDER BY sent_at DESC, id DESC LIMIT ?`, orgID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AlertDelivery
	for rows.Next() {
		var d AlertDelivery
		var sent int64
		if err := rows.Scan(&d.ID, &d.OrgID, &d.Channel, &d.ChannelName, &d.Rule, &d.RuleName, &d.TargetKey, &d.Status, &d.Detail, &sent); err != nil {
			return nil, err
		}
		d.SentAt = time.Unix(sent, 0)
		out = append(out, d)
	}
	return out, rows.Err()
}

// alertRuleChannelIDs decodes a rule's channel id list.
func alertRuleChannelIDs(r AlertRule) []int64 {
	var ids []int64
	_ = json.Unmarshal([]byte(r.ChannelIDsJSON), &ids)
	return ids
}

// alertRuleProjects decodes a rule's project key list.
func alertRuleProjects(r AlertRule) []string {
	var keys []string
	_ = json.Unmarshal([]byte(r.ProjectsJSON), &keys)
	return keys
}
