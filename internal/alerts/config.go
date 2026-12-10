package alerts

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/iniznet/nightpost/internal/store"
)

// Config is the -alerts-config JSON document, hot-reloaded on mtime change.
// No alert-configuration UI in M4: the file is the product surface .
type Config struct {
	BaseURL  string    `json:"base_url"`
	TickSecs int       `json:"tick_seconds"`
	Channels []Channel `json:"channels"`
	Rules    []Rule    `json:"rules"`
}

type Channel struct {
	ID string `json:"id"`
	// Name is the operator's label from the DB row. It never comes from the JSON
	// file, and it rides the delivery history so a renamed channel still reads.
	Name         string   `json:"-"`
	Type         string   `json:"type"` // "discord" | "email" | "slack" | "telegram" | "webhook"
	Webhook      string   `json:"webhook"`
	SMTPHost     string   `json:"smtp_host"`
	SMTPUser     string   `json:"smtp_user"`
	SMTPPass     string   `json:"smtp_pass"`
	From         string   `json:"from"`
	To           []string `json:"to"`
	StartTLS     bool     `json:"starttls"`
	BotToken     string   `json:"bot_token"` // telegram: bot credential, from the mounted file
	ChatID       string   `json:"chat_id"`   // telegram: destination chat or channel
	// APIBase overrides the Telegram API host so a gateway, or a region where
	// api.telegram.org is unreachable, can front the real API without a rebuild.
	// Empty means the public host.
	APIBase      string `json:"api_base"`
	HourlyCap    int    `json:"hourly_cap"`
	DailyCeiling int    `json:"daily_ceiling"`
}

type Rule struct {
	// Name, OrgID and MutedUntil are DB-only: a JSON file carries the trigger, the
	// row carries its identity inside a tenant.
	Name            string   `json:"-"`
	OrgID           int64    `json:"-"`
	MutedUntil      int64    `json:"-"`
	Type            string   `json:"type"` // new-issue | regression | count-window | p95-latency | heartbeat
	Projects        []string `json:"projects"`
	Channels        []string `json:"channels"`
	WindowMinutes   int      `json:"window_minutes"`
	Threshold       int64    `json:"threshold"`    // count-window: occurrences
	ThresholdMs     float64  `json:"threshold_ms"` // p95-latency
	CooldownMinutes int      `json:"cooldown_minutes"`
	Command         string   `json:"command"`          // heartbeat: command signature
	CadenceSeconds  int64    `json:"cadence_seconds"`  // heartbeat: expected period
	GraceMultiplier float64  `json:"grace_multiplier"` // heartbeat: alert after cadence x this (default 2)
	// Points is how many earlier releases form the release_regression baseline;
	// DropPoints is the crash-free drop from that baseline, in percentage points,
	// that fires the rule.
	Points     int     `json:"points"`
	DropPoints float64 `json:"drop_points"`
}

// ruleTypes is the closed set a config may name. The five shipped ids keep their
// hyphenated spelling because operator configs already reference them; the four
// triggers this increment adds use the plan's own names.
var ruleTypes = map[string]bool{
	"new-issue": true, "regression": true, "count-window": true, "p95-latency": true, "heartbeat": true,
	"missed_run": true, "query_slow": true, "span_unreported": true, "release_regression": true,
}

func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("alerts config: %w", err)
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("alerts config: %w", err)
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.TickSecs < 0 {
		return fmt.Errorf("alerts config: tick_seconds must be positive")
	}
	seen := map[string]bool{}
	for i, ch := range c.Channels {
		if ch.ID == "" || seen[ch.ID] {
			return fmt.Errorf("alerts config: channel %d: id empty or duplicate", i)
		}
		seen[ch.ID] = true
		switch ch.Type {
		case "discord", "slack", "webhook":
			if !strings.HasPrefix(ch.Webhook, "https://") && !strings.HasPrefix(ch.Webhook, "http://") {
				return fmt.Errorf("alerts config: channel %q: webhook must be an http(s) URL", ch.ID)
			}
		case "telegram":
			if ch.BotToken == "" || ch.ChatID == "" {
				return fmt.Errorf("alerts config: channel %q: bot_token and chat_id are required", ch.ID)
			}
			if ch.APIBase != "" && !strings.HasPrefix(ch.APIBase, "https://") && !strings.HasPrefix(ch.APIBase, "http://") {
				return fmt.Errorf("alerts config: channel %q: api_base must be an http(s) URL", ch.ID)
			}
		case "email":
			if ch.SMTPHost == "" || ch.From == "" || len(ch.To) == 0 {
				return fmt.Errorf("alerts config: channel %q: smtp_host, from and to are required", ch.ID)
			}
		default:
			return fmt.Errorf("alerts config: channel %q: unknown type %q", ch.ID, ch.Type)
		}
	}
	for i, r := range c.Rules {
		if !ruleTypes[r.Type] {
			return fmt.Errorf("alerts config: rule %d: unknown type %q", i, r.Type)
		}
		if len(r.Channels) == 0 {
			return fmt.Errorf("alerts config: rule %d (%s): no channels", i, r.Type)
		}
		for _, ch := range r.Channels {
			if !seen[ch] {
				return fmt.Errorf("alerts config: rule %d (%s): unknown channel %q", i, r.Type, ch)
			}
		}
		switch r.Type {
		case "count-window":
			if r.Threshold <= 0 {
				return fmt.Errorf("alerts config: rule %d: threshold must be positive", i)
			}
		case "p95-latency":
			if r.ThresholdMs <= 0 {
				return fmt.Errorf("alerts config: rule %d: threshold_ms must be positive", i)
			}
		case "heartbeat":
			if r.Command == "" || r.CadenceSeconds <= 0 || len(r.Projects) == 0 {
				return fmt.Errorf("alerts config: rule %d: heartbeat needs command, cadence_seconds and projects", i)
			}
		case "query_slow":
			if r.ThresholdMs <= 0 {
				return fmt.Errorf("alerts config: rule %d: query_slow needs a positive threshold_ms", i)
			}
		case "release_regression":
			if r.DropPoints <= 0 {
				return fmt.Errorf("alerts config: rule %d: release_regression needs a positive drop_points", i)
			}
		}
	}
	return nil
}

func (c *Config) Channel(id string) *Channel {
	for i := range c.Channels {
		if c.Channels[i].ID == id {
			return &c.Channels[i]
		}
	}
	return nil
}

// orgID answers the tenant this rule belongs to; a file-configured rule (tests,
// and a volume that has not been seeded yet) belongs to the default org.
func (r Rule) orgID() int64 {
	if r.OrgID == 0 {
		return store.DefaultOrgID
	}
	return r.OrgID
}

func (r Rule) cooldownMinutes() int {
	if r.CooldownMinutes > 0 {
		return r.CooldownMinutes
	}
	return 60
}

func (r Rule) windowMinutes() int {
	if r.WindowMinutes > 0 {
		return r.WindowMinutes
	}
	return 15
}
