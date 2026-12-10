package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// TestAlertConfigIsOrgScoped is the storage half of the cross-tenant guarantee:
// a channel or rule is only reachable through its own org, and a rule may not
// name a project or channel that belongs to another one.
func TestAlertConfigIsOrgScoped(t *testing.T) {
	st := newTestStore(t)
	orgA, err := st.CreateOrg("Client A", "client-a")
	if err != nil {
		t.Fatalf("org a: %v", err)
	}
	orgB, err := st.CreateOrg("Client B", "client-b")
	if err != nil {
		t.Fatalf("org b: %v", err)
	}
	for _, p := range []struct {
		key string
		org int64
	}{{"proj-a", orgA}, {"proj-b", orgB}} {
		if err := st.EnsureProject(p.key); err != nil {
			t.Fatalf("project %s: %v", p.key, err)
		}
		if err := st.AssignProjectToOrg(p.key, p.org); err != nil {
			t.Fatalf("assign %s: %v", p.key, err)
		}
	}
	chA, err := st.UpsertAlertChannel(AlertChannel{OrgID: orgA, Name: "a-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"https://a.example/hook"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel a: %v", err)
	}
	chB, err := st.UpsertAlertChannel(AlertChannel{OrgID: orgB, Name: "b-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"https://b.example/hook"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel b: %v", err)
	}
	if _, err := st.AlertChannel(orgB, chA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("client B reading client A's channel = %v, want sql.ErrNoRows", err)
	}

	// A foreign project is refused before the row exists.
	if _, err := st.UpsertAlertRule(AlertRule{OrgID: orgA, Name: "cross", Type: "new-issue",
		ProjectsJSON: `["proj-b"]`, ChannelIDsJSON: `[` + itoa64(chA) + `]`, Enabled: true}); !errors.Is(err, ErrAlertForeignRef) {
		t.Fatalf("rule naming a foreign project = %v, want ErrAlertForeignRef", err)
	}
	// A foreign channel is refused too.
	if _, err := st.UpsertAlertRule(AlertRule{OrgID: orgA, Name: "cross", Type: "new-issue",
		ProjectsJSON: `["proj-a"]`, ChannelIDsJSON: `[` + itoa64(chB) + `]`, Enabled: true}); !errors.Is(err, ErrAlertForeignRef) {
		t.Fatalf("rule naming a foreign channel = %v, want ErrAlertForeignRef", err)
	}

	ruleA, err := st.UpsertAlertRule(AlertRule{OrgID: orgA, Name: "a-new", Type: "new-issue",
		ProjectsJSON: `["proj-a"]`, ChannelIDsJSON: `[` + itoa64(chA) + `]`, CooldownMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatalf("rule a: %v", err)
	}
	if _, err := st.AlertRule(orgB, ruleA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("client B reading client A's rule = %v, want sql.ErrNoRows", err)
	}
	// A channel a rule still uses cannot be deleted: a silently disarmed rule is a
	// missing alert nobody notices.
	if err := st.DeleteAlertChannel(orgA, chA); !errors.Is(err, ErrAlertChannelInUse) {
		t.Fatalf("deleting a channel in use = %v, want ErrAlertChannelInUse", err)
	}
	if err := st.DeleteAlertRule(orgA, ruleA); err != nil {
		t.Fatalf("delete rule: %v", err)
	}
	if err := st.DeleteAlertChannel(orgA, chA); err != nil {
		t.Fatalf("delete channel after its rule: %v", err)
	}

	channels, rules, err := st.AllEnabledAlertConfigs()
	if err != nil {
		t.Fatalf("all configs: %v", err)
	}
	if len(channels) != 1 || channels[0].Name != "b-hook" {
		t.Fatalf("enabled channels = %+v, want only b-hook", channels)
	}
	if len(rules) != 0 {
		t.Fatalf("enabled rules = %+v, want none", rules)
	}
}

// TestDeliveryStatusGatesCooldownAndCap is guard 4 at the ledger: only a 'sent'
// row starts a cooldown or counts against a cap. A failed attempt must retry, and
// a muted rule must not burn the channel's budget.
func TestDeliveryStatusGatesCooldownAndCap(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()

	if err := st.RecordAlertDelivery(AlertDelivery{OrgID: DefaultOrgID, Channel: "1", ChannelName: "ops",
		Rule: "new-issue", RuleName: "Ops", TargetKey: "proj|fp", Status: AlertStatusFailed,
		Detail: "webhook: status 500: <url redacted>", SentAt: now}); err != nil {
		t.Fatalf("record failed: %v", err)
	}
	if last, _ := st.LastAlertSent("new-issue", "proj|fp"); last != 0 {
		t.Fatalf("a failed row started a cooldown: last = %d", last)
	}
	if n, _ := st.ChannelAlertCount("1", 0); n != 0 {
		t.Fatalf("a failed row burned the cap: count = %d", n)
	}
	if last, _ := st.LastAlertRecorded("new-issue", "proj|fp"); last == 0 {
		t.Fatal("the any-status ledger must still see the failed row (it gates the retry write)")
	}

	if err := st.RecordAlertDelivery(AlertDelivery{OrgID: DefaultOrgID, Channel: "1", ChannelName: "ops",
		Rule: "new-issue", RuleName: "Ops", TargetKey: "proj|fp", Status: AlertStatusSuppressed,
		Detail: "muted", SentAt: now}); err != nil {
		t.Fatalf("record suppressed: %v", err)
	}
	if n, _ := st.ChannelAlertCount("1", 0); n != 0 {
		t.Fatalf("a suppressed row burned the cap: count = %d", n)
	}

	if err := st.RecordAlertDelivery(AlertDelivery{OrgID: DefaultOrgID, Channel: "1", ChannelName: "ops",
		Rule: "new-issue", RuleName: "Ops", TargetKey: "proj|fp", Status: AlertStatusSent, SentAt: now}); err != nil {
		t.Fatalf("record sent: %v", err)
	}
	if last, _ := st.LastAlertSent("new-issue", "proj|fp"); last != now.Unix() {
		t.Fatalf("a sent row must start the cooldown: last = %d, want %d", last, now.Unix())
	}
	if n, _ := st.ChannelAlertCount("1", 0); n != 1 {
		t.Fatalf("a sent row must count toward the cap: count = %d, want 1", n)
	}

	rows, err := st.AlertDeliveries(DefaultOrgID, 10)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("delivery rows = %d, want 3", len(rows))
	}
	if rows[0].Status != AlertStatusSent || rows[0].ChannelName != "ops" || rows[0].RuleName != "Ops" {
		t.Fatalf("newest row = %+v, want the sent row with its labels", rows[0])
	}

	// Retention prunes delivery history of every status, not only 'sent'.
	pruned, err := st.PruneAlertsBefore(now.Add(time.Hour).Unix(), 100)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("pruned %d rows, want 3", pruned)
	}
	if rows, _ := st.AlertDeliveries(DefaultOrgID, 10); len(rows) != 0 {
		t.Fatalf("rows survived the prune: %d", len(rows))
	}
}

func itoa64(v int64) string {
	const digits = "0123456789"
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v%10]
		v /= 10
	}
	return string(buf[i:])
}
