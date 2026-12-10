package alerts

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

const seedDoc = `{
  "base_url": "https://nightpost.example",
  "tick_seconds": 45,
  "channels": [
    {"id": "ops", "type": "webhook", "webhook": "https://ops.example/hook", "hourly_cap": 10}
  ],
  "rules": [
    {"type": "new-issue", "projects": ["front"], "channels": ["ops"], "cooldown_minutes": 30}
  ]
}`

// TestSeedFromConfigRunsOnce is guard 1: the JSON file is a ONE-TIME seed. A
// second boot, or a later edit of the file, must leave the database untouched.
func TestSeedFromConfigRunsOnce(t *testing.T) {
	st := testStore(t)
	path := filepath.Join(t.TempDir(), "alerts.json")
	if err := os.WriteFile(path, []byte(seedDoc), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	seeded, err := SeedFromConfig(st, cfg)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if !seeded {
		t.Fatal("an empty database with a config must seed")
	}
	channels, err := st.ListAlertChannels(store.DefaultOrgID)
	if err != nil {
		t.Fatalf("channels: %v", err)
	}
	if len(channels) != 1 || channels[0].Name != "ops" || channels[0].HourlyCap != 10 {
		t.Fatalf("seeded channels = %+v", channels)
	}
	rules, err := st.ListAlertRules(store.DefaultOrgID)
	if err != nil {
		t.Fatalf("rules: %v", err)
	}
	if len(rules) != 1 || rules[0].Type != "new-issue" || rules[0].CooldownMinutes != 30 {
		t.Fatalf("seeded rules = %+v", rules)
	}
	if v, _ := st.Setting(store.SettingAlertsSeeded); v != "1" {
		t.Fatalf("sentinel = %q, want 1", v)
	}
	if v, _ := st.Setting(store.SettingAlertsBaseURL); v != "https://nightpost.example" {
		t.Fatalf("base url = %q", v)
	}
	if v := st.SettingInt(store.SettingAlertsTickSeconds, 0); v != 45 {
		t.Fatalf("tick = %d, want 45", v)
	}

	// Edit the file, seed again: the database wins.
	changed := `{
  "channels": [{"id": "other", "type": "webhook", "webhook": "https://other.example/hook"}],
  "rules": [{"type": "regression", "projects": ["front"], "channels": ["other"]}]
}`
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}
	cfg2, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	seeded, err = SeedFromConfig(st, cfg2)
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if seeded {
		t.Fatal("a second boot must not seed again")
	}
	channels, _ = st.ListAlertChannels(store.DefaultOrgID)
	if len(channels) != 1 || channels[0].Name != "ops" {
		t.Fatalf("channels after the second boot = %+v, want the original ops", channels)
	}
}

// TestSeedRefusesToOverwriteAForeignConfig covers a volume that was configured
// through the UI before the sentinel existed: rows win, and the sentinel is
// recorded so the file is never consulted again.
func TestSeedRefusesToOverwriteAForeignConfig(t *testing.T) {
	st := testStore(t)
	if _, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: store.DefaultOrgID, Name: "manual",
		Type: "webhook", ConfigJSON: `{"webhook":"https://manual.example/hook"}`, Enabled: true}); err != nil {
		t.Fatalf("channel: %v", err)
	}
	seeded, err := SeedFromConfig(st, &Config{Channels: []Channel{{ID: "file", Type: "webhook", Webhook: "https://file.example/hook"}}})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if seeded {
		t.Fatal("an already configured database must not be seeded over")
	}
	channels, _ := st.ListAlertChannels(store.DefaultOrgID)
	if len(channels) != 1 || channels[0].Name != "manual" {
		t.Fatalf("channels = %+v, want the operator's manual one", channels)
	}
	if v, _ := st.Setting(store.SettingAlertsSeeded); v != "1" {
		t.Fatalf("sentinel = %q, want 1 so the file is never read again", v)
	}
}
