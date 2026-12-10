package alerts

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/iniznet/nightpost/internal/store"
)

// SeedFromConfig imports a -alerts-config document into the default org exactly
// once. It is the upgrade path for a volume that used to be configured by a file:
// the first boot writes those channels and rules into the database, and from then
// on the database is authoritative — editing the file changes nothing.
//
// The sentinel and the row count are both checked. The sentinel stops a second
// seed after an operator deletes every channel on purpose; the row count stops a
// seed over a configuration that predates the sentinel.
func SeedFromConfig(st *store.Store, cfg *Config) (bool, error) {
	if cfg == nil {
		return false, nil
	}
	seeded, err := st.Setting(store.SettingAlertsSeeded)
	if err != nil {
		return false, err
	}
	if seeded == "1" {
		return false, nil
	}
	n, err := st.AlertConfigRows()
	if err != nil {
		return false, err
	}
	if n > 0 {
		// A configured database always wins; record the decision so the file is
		// never consulted again.
		return false, st.SetSettingRaw(store.SettingAlertsSeeded, "1")
	}

	channelIDs := make(map[string]int64, len(cfg.Channels))
	for _, ch := range cfg.Channels {
		blob, err := ChannelToStore(ch)
		if err != nil {
			return false, fmt.Errorf("seed channel %q: %w", ch.ID, err)
		}
		id, err := st.UpsertAlertChannel(store.AlertChannel{
			OrgID: store.DefaultOrgID, Name: ch.ID, Type: ch.Type, ConfigJSON: blob,
			HourlyCap: ch.HourlyCap, DailyCeiling: ch.DailyCeiling, Enabled: true,
		})
		if err != nil {
			return false, fmt.Errorf("seed channel %q: %w", ch.ID, err)
		}
		channelIDs[ch.ID] = id
	}
	for i, r := range cfg.Rules {
		ids := make([]int64, 0, len(r.Channels))
		for _, ref := range r.Channels {
			id, ok := channelIDs[ref]
			if !ok {
				return false, fmt.Errorf("seed rule %d: unknown channel %q", i, ref)
			}
			ids = append(ids, id)
		}
		projects, err := json.Marshal(r.Projects)
		if err != nil {
			return false, err
		}
		chans, err := json.Marshal(ids)
		if err != nil {
			return false, err
		}
		params, err := RuleParamsToStore(r)
		if err != nil {
			return false, err
		}
		name := r.Name
		if name == "" {
			name = r.Type
			if len(r.Projects) > 0 {
				name += " " + r.Projects[0]
			}
		}
		if _, err := st.UpsertAlertRule(store.AlertRule{
			OrgID: store.DefaultOrgID, Name: name, Type: r.Type,
			ProjectsJSON: string(projects), ChannelIDsJSON: string(chans), ParamsJSON: params,
			CooldownMinutes: r.CooldownMinutes, Enabled: true,
		}); err != nil {
			return false, fmt.Errorf("seed rule %d: %w", i, err)
		}
	}
	if cfg.BaseURL != "" {
		if err := st.SetSettingRaw(store.SettingAlertsBaseURL, cfg.BaseURL); err != nil {
			return false, err
		}
	}
	if cfg.TickSecs > 0 {
		if err := st.SetSettingRaw(store.SettingAlertsTickSeconds, strconv.Itoa(cfg.TickSecs)); err != nil {
			return false, err
		}
	}
	return true, st.SetSettingRaw(store.SettingAlertsSeeded, "1")
}
