package web

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/alerts"
	"github.com/iniznet/nightpost/internal/store"
)

// Configure ▸ Alerts. Channels and rules live in SQLite, scoped by org; this page
// is the whole product surface for them, server-rendered, zero JavaScript.
//
// Secrets are write-only. A secret field renders empty with a hint, and an empty
// field on save keeps the stored value, so the page can show that a webhook or a
// bot token exists without ever putting it in the HTML.

// AlertChannelRow is one channel as the page renders it.
type AlertChannelRow struct {
	store.AlertChannel
	TypeLabel string
	Caps      string
	Masked    string
	Enabled   string
}

// AlertRuleRow is one rule as the page renders it.
type AlertRuleRow struct {
	store.AlertRule
	Projects     []string
	ChannelNames []string
	MutedLabel   string
	Muted        bool
	Enabled      string
}

// AlertDeliveryRow is one delivery-history row.
type AlertDeliveryRow struct {
	When    time.Time
	Rule    string
	Channel string
	Target  string
	Status  string
	Detail  string
}

// channelForm is the edit form's state, all strings so a template can print it.
type channelForm struct {
	ID, Name, Type          string
	Webhook                 string
	SMTPHost, SMTPUser      string
	SMTPPass                string
	From, To                string
	BotToken, ChatID        string
	APIBase                 string
	StartTLS                bool
	HourlyCap, DailyCeiling string
	Enabled                 bool
	Editing                 bool
	HasWebhook, HasToken    bool
	HasPass                 bool
}

// ruleForm is the rule edit form's state.
type ruleForm struct {
	ID, Name, Type            string
	Projects, ChannelIDs      []string
	CooldownMinutes           string
	WindowMinutes             string
	Threshold                 string
	ThresholdMs               string
	Command                   string
	CadenceSeconds            string
	GraceMultiplier           string
	Points                    string
	DropPoints                string
	Enabled                   bool
	Editing                   bool
}

func (s *server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	s.renderAlerts(w, r, nil)
}

// alertsOrg resolves the active org for this page and proves the caller may
// manage its alerts. A viewer is refused (403) before any read; a foreign org is
// 404, because the page must not confirm that another tenant exists.
func (s *server) alertsOrg(w http.ResponseWriter, r *http.Request) (store.Org, toolbar, bool) {
	if !accessScope(r).canWriteAny() {
		s.failStatus(w, r, http.StatusForbidden, "your role cannot manage alerts")
		return store.Org{}, toolbar{}, false
	}
	return s.pageOrg(w, r)
}

// pageOrg resolves the active org for a read page, allowing a viewer. The scope
// still decides: a foreign ?org= is 404 before anything renders.
func (s *server) pageOrg(w http.ResponseWriter, r *http.Request) (store.Org, toolbar, bool) {
	sc := accessScope(r)
	// Alerts and the digest are configure pages: an org with zero projects must
	// still configure them (#44).
	t, ok := s.scopedConfigure(w, r)
	if !ok {
		return store.Org{}, t, false
	}
	if !sc.unrestricted() {
		o, ok := sc.orgBySlug(t.Org)
		if !ok {
			http.NotFound(w, r)
			return store.Org{}, t, false
		}
		return store.Org{ID: o.OrgID, Name: o.Name, Slug: o.Slug}, t, true
	}
	if t.Org != "" {
		o, err := s.st.OrgBySlug(t.Org)
		if err != nil {
			http.NotFound(w, r)
			return store.Org{}, t, false
		}
		return o, t, true
	}
	// A super-admin with no org selected manages the first org. Pinning it in the
	// toolbar keeps every link and form on the same tenant.
	orgs, err := s.st.ListOrgs()
	if err != nil || len(orgs) == 0 {
		s.fail(w, r, err)
		return store.Org{}, t, false
	}
	t.Org = orgs[0].Slug
	return orgs[0], t, true
}

func (s *server) renderAlerts(w http.ResponseWriter, r *http.Request, extra map[string]any) {
	org, t, ok := s.alertsOrg(w, r)
	if !ok {
		return
	}
	channels, err := s.st.ListAlertChannels(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rules, err := s.st.ListAlertRules(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	deliveries, err := s.st.AlertDeliveries(org.ID, 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	projects, err := s.st.ProjectsInOrg(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}

	names := make(map[int64]string, len(channels))
	chRows := make([]AlertChannelRow, 0, len(channels))
	for _, c := range channels {
		names[c.ID] = c.Name
		chRows = append(chRows, AlertChannelRow{
			AlertChannel: c, TypeLabel: c.Type, Caps: capsLabel(c), Masked: maskedChannel(c),
			Enabled: onOff(c.Enabled),
		})
	}
	ruleRows := make([]AlertRuleRow, 0, len(rules))
	now := time.Now().Unix()
	for _, rl := range rules {
		var keys []string
		_ = json.Unmarshal([]byte(rl.ProjectsJSON), &keys)
		var ids []int64
		_ = json.Unmarshal([]byte(rl.ChannelIDsJSON), &ids)
		named := make([]string, 0, len(ids))
		for _, id := range ids {
			if n, ok := names[id]; ok {
				named = append(named, n)
			} else {
				named = append(named, "#"+strconv.FormatInt(id, 10))
			}
		}
		muted := rl.MutedUntil > now
		label := "active"
		if muted {
			label = "muted until " + time.Unix(rl.MutedUntil, 0).UTC().Format("2006-01-02 15:04") + " UTC"
		} else if !rl.Enabled {
			label = "disabled"
		}
		ruleRows = append(ruleRows, AlertRuleRow{
			AlertRule: rl, Projects: keys, ChannelNames: named, Muted: muted,
			MutedLabel: label, Enabled: onOff(rl.Enabled),
		})
	}
	delRows := make([]AlertDeliveryRow, 0, len(deliveries))
	for _, d := range deliveries {
		delRows = append(delRows, AlertDeliveryRow{
			When: d.SentAt, Rule: firstNonEmpty(d.RuleName, d.Rule), Channel: firstNonEmpty(d.ChannelName, d.Channel),
			Target: d.TargetKey, Status: d.Status, Detail: d.Detail,
		})
	}

	data := s.baseData(r, t, PageAlerts)
	data["Org"] = org
	data["ChannelRows"] = chRows
	data["RuleRows"] = ruleRows
	data["Deliveries"] = delRows
	data["Projects"] = projects
	data["ChannelOptions"] = chRows
	data["RuleTypes"] = store.AlertRuleTypes
	data["ChannelTypes"] = store.AlertChannelTypes
	data["ChForm"] = channelForm{Type: "webhook", Enabled: true, HourlyCap: "0", DailyCeiling: "0"}
	data["RuleForm"] = ruleForm{Type: "new-issue", CooldownMinutes: "60", WindowMinutes: "15", Enabled: true}

	// ?edit=channel:3 or ?edit=rule:5 prefills the same form. Zero JS, one form.
	switch edit := r.URL.Query().Get("edit"); {
	case strings.HasPrefix(edit, "channel:"):
		if id, err := strconv.ParseInt(strings.TrimPrefix(edit, "channel:"), 10, 64); err == nil {
			if c, err := s.st.AlertChannel(org.ID, id); err == nil {
				data["ChForm"] = channelFormFrom(*c)
			}
		}
	case strings.HasPrefix(edit, "rule:"):
		if id, err := strconv.ParseInt(strings.TrimPrefix(edit, "rule:"), 10, 64); err == nil {
			if rl, err := s.st.AlertRule(org.ID, id); err == nil {
				data["RuleForm"] = ruleFormFrom(*rl)
			}
		}
	}
	for k, v := range extra {
		data[k] = v
	}
	if err := s.alerts.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("render alerts: %v", err)
	}
}

// alertOrgFromForm resolves the org a mutation names, scoped to the caller.
func (s *server) alertOrgFromForm(w http.ResponseWriter, r *http.Request) (store.Org, bool) {
	sc := accessScope(r)
	if !sc.canWriteAny() {
		s.failStatus(w, r, http.StatusForbidden, "your role cannot manage alerts")
		return store.Org{}, false
	}
	slug := strings.TrimSpace(r.FormValue("org"))
	if sc.unrestricted() {
		o, err := s.st.OrgBySlug(slug)
		if err != nil {
			http.NotFound(w, r)
			return store.Org{}, false
		}
		return o, true
	}
	o, ok := sc.orgBySlug(slug)
	if !ok {
		http.NotFound(w, r)
		return store.Org{}, false
	}
	return store.Org{ID: o.OrgID, Name: o.Name, Slug: o.Slug}, true
}

func (s *server) handleAlertChannelSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin alert save rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	var existing *store.AlertChannel
	if id > 0 {
		c, err := s.st.AlertChannel(org.ID, id)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		existing = c
	}
	ch := alerts.Channel{
		Type:         strings.TrimSpace(r.FormValue("type")),
		Webhook:      strings.TrimSpace(r.FormValue("webhook")),
		SMTPHost:     strings.TrimSpace(r.FormValue("smtp_host")),
		SMTPUser:     strings.TrimSpace(r.FormValue("smtp_user")),
		SMTPPass:     r.FormValue("smtp_pass"),
		From:         strings.TrimSpace(r.FormValue("from")),
		BotToken:     strings.TrimSpace(r.FormValue("bot_token")),
		ChatID:       strings.TrimSpace(r.FormValue("chat_id")),
		APIBase:      strings.TrimSpace(r.FormValue("api_base")),
		StartTLS:     r.FormValue("starttls") != "",
		HourlyCap:    atoiDefault(r.FormValue("hourly_cap"), 0),
		DailyCeiling: atoiDefault(r.FormValue("daily_ceiling"), 0),
	}
	// A blank secret field means "keep what is stored": the page never renders the
	// value, so an operator cannot accidentally copy it back.
	if existing != nil {
		keepSecrets(&ch, *existing)
	}
	for _, to := range strings.Split(r.FormValue("to"), ",") {
		if t := strings.TrimSpace(to); t != "" {
			ch.To = append(ch.To, t)
		}
	}
	if err := alerts.ValidateChannel(ch); err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": err.Error(), "ChForm": channelFormFromChannel(ch, id)})
		return
	}
	blob, err := alerts.ChannelToStore(ch)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	savedID, err := s.st.UpsertAlertChannel(store.AlertChannel{
		ID: id, OrgID: org.ID, Name: name, Type: ch.Type, ConfigJSON: blob,
		HourlyCap: ch.HourlyCap, DailyCeiling: ch.DailyCeiling, Enabled: r.FormValue("enabled") != "",
	})
	if err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.channel.save", org.Slug, name+" ("+ch.Type+", #"+strconv.FormatInt(savedID, 10)+")")
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": "Saved channel " + name})
}

func (s *server) handleAlertChannelDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin alert delete rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	c, err := s.st.AlertChannel(org.ID, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.st.DeleteAlertChannel(org.ID, id); err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.channel.delete", org.Slug, c.Name)
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": "Deleted channel " + c.Name})
}

// handleAlertChannelTest sends one real message through the same sender the
// dispatcher uses, and records the result in delivery history.
func (s *server) handleAlertChannelTest(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin alert test rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	row, err := s.st.AlertChannel(org.ID, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ch, err := alerts.ChannelFromStore(*row)
	if err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": "Channel config is unreadable: " + err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sendErr := alerts.TestChannel(ctx, ch)
	delivery := store.AlertDelivery{
		OrgID: org.ID, Channel: ch.ID, ChannelName: row.Name, Rule: "test", RuleName: "Send test",
		TargetKey: row.Name, SentAt: time.Now(),
	}
	if sendErr != nil {
		delivery.Status = store.AlertStatusFailed
		delivery.Detail = alerts.SanitizeError(sendErr)
		if err := s.st.RecordAlertDelivery(delivery); err != nil {
			log.Printf("alerts: record test failure: %v", err)
		}
		_ = s.st.RecordAdminAction(s.actor(r), "alert.channel.test", org.Slug, row.Name+" failed")
		s.renderAlerts(w, r, map[string]any{"Error": "Test failed: " + delivery.Detail})
		return
	}
	delivery.Status = store.AlertStatusSent
	if err := s.st.RecordAlertDelivery(delivery); err != nil {
		log.Printf("alerts: record test send: %v", err)
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.channel.test", org.Slug, row.Name+" sent")
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": "Test sent to " + row.Name})
}

func (s *server) handleAlertRuleSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin rule save rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if id > 0 {
		if _, err := s.st.AlertRule(org.ID, id); err != nil {
			http.NotFound(w, r)
			return
		}
	}
	rule := alerts.Rule{
		Type:            strings.TrimSpace(r.FormValue("type")),
		Projects:        nonEmpty(r.Form["projects"]),
		WindowMinutes:   atoiDefault(r.FormValue("window_minutes"), 0),
		Threshold:       int64(atoiDefault(r.FormValue("threshold"), 0)),
		ThresholdMs:     atofDefault(r.FormValue("threshold_ms"), 0),
		CooldownMinutes: atoiDefault(r.FormValue("cooldown_minutes"), 0),
		Command:         strings.TrimSpace(r.FormValue("command")),
		CadenceSeconds:  int64(atoiDefault(r.FormValue("cadence_seconds"), 0)),
		GraceMultiplier: atofDefault(r.FormValue("grace_multiplier"), 0),
		Points:          atoiDefault(r.FormValue("points"), 0),
		DropPoints:      atofDefault(r.FormValue("drop_points"), 0),
	}
	var channelIDs []int64
	for _, raw := range nonEmpty(r.Form["channels"]) {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			channelIDs = append(channelIDs, n)
		}
	}
	if len(rule.Projects) == 0 {
		s.renderAlerts(w, r, map[string]any{"Error": "A rule needs at least one project."})
		return
	}
	if len(channelIDs) == 0 {
		s.renderAlerts(w, r, map[string]any{"Error": "A rule needs at least one channel."})
		return
	}
	projects, err := json.Marshal(rule.Projects)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	chans, err := json.Marshal(channelIDs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	params, err := alerts.RuleParamsToStore(rule)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	savedID, err := s.st.UpsertAlertRule(store.AlertRule{
		ID: id, OrgID: org.ID, Name: name, Type: rule.Type,
		ProjectsJSON: string(projects), ChannelIDsJSON: string(chans), ParamsJSON: params,
		CooldownMinutes: rule.CooldownMinutes, Enabled: r.FormValue("enabled") != "",
	})
	if err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.rule.save", org.Slug, name+" ("+rule.Type+", #"+strconv.FormatInt(savedID, 10)+")")
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": "Saved rule " + name})
}

func (s *server) handleAlertRuleDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin rule delete rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	rule, err := s.st.AlertRule(org.ID, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if err := s.st.DeleteAlertRule(org.ID, id); err != nil {
		s.renderAlerts(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.rule.delete", org.Slug, rule.Name)
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": "Deleted rule " + rule.Name})
}

// handleAlertRuleMute silences one rule for a preset. 0 unmutes.
func (s *server) handleAlertRuleMute(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin rule mute rejected", http.StatusForbidden)
		return
	}
	org, ok := s.alertOrgFromForm(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	rule, err := s.st.AlertRule(org.ID, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	secs := int64(atoiDefault(r.FormValue("seconds"), 0))
	if secs < 0 || secs > 30*24*3600 {
		s.failStatus(w, r, http.StatusBadRequest, "bad mute window")
		return
	}
	until := int64(0)
	label := "unmuted"
	if secs > 0 {
		until = time.Now().Unix() + secs
		label = "muted for " + (time.Duration(secs) * time.Second).String()
	}
	if err := s.st.SetAlertRuleMutedUntil(org.ID, id, until); err != nil {
		s.fail(w, r, err)
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "alert.rule.mute", org.Slug, rule.Name+" "+label)
	w.Header().Set("Cache-Control", "no-store")
	s.renderAlerts(w, r, map[string]any{"Flash": rule.Name + " " + label})
}

// --- small helpers -------------------------------------------------------

func onOff(v bool) string {
	if v {
		return "enabled"
	}
	return "disabled"
}

func capsLabel(c store.AlertChannel) string {
	if c.HourlyCap == 0 && c.DailyCeiling == 0 {
		return "no cap"
	}
	return strconv.Itoa(c.HourlyCap) + "/h · " + strconv.Itoa(c.DailyCeiling) + "/24h"
}

// maskedChannel is the ONLY thing the page may print about a secret.
func maskedChannel(c store.AlertChannel) string {
	ch, err := alerts.ChannelFromStore(c)
	if err != nil {
		return "unreadable config"
	}
	switch c.Type {
	case "telegram":
		return "token " + maskTail(ch.BotToken) + " · chat " + ch.ChatID
	case "email":
		secret := "no auth"
		if ch.SMTPPass != "" || ch.SMTPUser != "" {
			secret = "pass " + maskTail(ch.SMTPPass)
		}
		return ch.SMTPHost + " · " + secret
	default:
		return "webhook " + maskTail(ch.Webhook)
	}
}

// maskTail keeps at most the last four characters of a secret.
func maskTail(secret string) string {
	if secret == "" {
		return "not set"
	}
	r := []rune(secret)
	if len(r) <= 4 {
		return "••••"
	}
	return "••••" + string(r[len(r)-4:])
}

// keepSecrets copies the stored secrets into a blank form submission.
func keepSecrets(ch *alerts.Channel, existing store.AlertChannel) {
	old, err := alerts.ChannelFromStore(existing)
	if err != nil {
		return
	}
	if ch.Webhook == "" {
		ch.Webhook = old.Webhook
	}
	if ch.BotToken == "" {
		ch.BotToken = old.BotToken
	}
	if ch.SMTPPass == "" {
		ch.SMTPPass = old.SMTPPass
	}
}

func channelFormFrom(c store.AlertChannel) channelForm {
	ch, err := alerts.ChannelFromStore(c)
	if err != nil {
		return channelForm{ID: strconv.FormatInt(c.ID, 10), Name: c.Name, Type: c.Type, Enabled: c.Enabled, Editing: true}
	}
	return channelFormFromChannel(ch, c.ID)
}

func channelFormFromChannel(ch alerts.Channel, id int64) channelForm {
	f := channelForm{
		ID: strconv.FormatInt(id, 10), Type: ch.Type, Webhook: "",
		SMTPHost: ch.SMTPHost, SMTPUser: ch.SMTPUser, SMTPPass: "",
		From: ch.From, To: strings.Join(ch.To, ", "), BotToken: "", ChatID: ch.ChatID,
		APIBase: ch.APIBase, StartTLS: ch.StartTLS,
		HourlyCap: strconv.Itoa(ch.HourlyCap), DailyCeiling: strconv.Itoa(ch.DailyCeiling),
		Enabled: true, Editing: id > 0,
		HasWebhook: ch.Webhook != "", HasToken: ch.BotToken != "", HasPass: ch.SMTPPass != "",
	}
	return f
}

func ruleFormFrom(rl store.AlertRule) ruleForm {
	f := ruleForm{
		ID: strconv.FormatInt(rl.ID, 10), Name: rl.Name, Type: rl.Type,
		CooldownMinutes: strconv.Itoa(rl.CooldownMinutes), Enabled: rl.Enabled, Editing: true,
	}
	_ = json.Unmarshal([]byte(rl.ProjectsJSON), &f.Projects)
	var ids []int64
	_ = json.Unmarshal([]byte(rl.ChannelIDsJSON), &ids)
	for _, id := range ids {
		f.ChannelIDs = append(f.ChannelIDs, strconv.FormatInt(id, 10))
	}
	var params alerts.Rule
	if err := json.Unmarshal([]byte(rl.ParamsJSON), &params); err == nil {
		f.WindowMinutes = intString(params.WindowMinutes)
		f.Threshold = intString(int(params.Threshold))
		f.ThresholdMs = floatString(params.ThresholdMs)
		f.Command = params.Command
		f.CadenceSeconds = intString(int(params.CadenceSeconds))
		f.GraceMultiplier = floatString(params.GraceMultiplier)
		f.Points = intString(params.Points)
		f.DropPoints = floatString(params.DropPoints)
	}
	return f
}

func intString(v int) string {
	if v == 0 {
		return ""
	}
	return strconv.Itoa(v)
}

func floatString(v float64) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func nonEmpty(vals []string) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func atoiDefault(raw string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil {
		return n
	}
	return def
}

func atofDefault(raw string, def float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
		return v
	}
	return def
}


