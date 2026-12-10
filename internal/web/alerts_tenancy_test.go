package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// TestAlertRoutesAreScoped is guard 7: a viewer cannot reach Configure ▸ Alerts
// at all, and an org owner cannot touch another org's channel or rule.
func TestAlertRoutesAreScoped(t *testing.T) {
	fx := openTenancyServer(t)
	id := fx.ids

	chA, err := fx.st.UpsertAlertChannel(store.AlertChannel{OrgID: id.orgA, Name: "a-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"https://a.example/hook"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel a: %v", err)
	}
	chB, err := fx.st.UpsertAlertChannel(store.AlertChannel{OrgID: id.orgB, Name: "b-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"https://b.example/hook"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel b: %v", err)
	}
	ruleB, err := fx.st.UpsertAlertRule(store.AlertRule{OrgID: id.orgB, Name: "b-rule", Type: "new-issue",
		ProjectsJSON: `["proj-b"]`, ChannelIDsJSON: fmt.Sprintf(`[%d]`, chB), CooldownMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatalf("rule b: %v", err)
	}

	// A viewer may not even render the page.
	if code, _ := fx.do(t, "viewer-a", http.MethodGet, "/alerts", nil); code != http.StatusForbidden {
		t.Errorf("viewer GET /alerts = %d, want 403", code)
	}
	posts := []struct {
		path string
		form url.Values
	}{
		{"/alerts/channels/save", url.Values{"org": {"client-a"}, "name": {"x"}, "type": {"webhook"}, "webhook": {"https://x.example"}}},
		{"/alerts/channels/delete", url.Values{"org": {"client-a"}, "id": {itoa(chA)}}},
		{"/alerts/channels/test", url.Values{"org": {"client-a"}, "id": {itoa(chA)}}},
		{"/alerts/rules/save", url.Values{"org": {"client-a"}, "name": {"x"}, "type": {"new-issue"}}},
		{"/alerts/rules/delete", url.Values{"org": {"client-a"}, "id": {"1"}}},
		{"/alerts/rules/mute", url.Values{"org": {"client-a"}, "id": {"1"}, "seconds": {"3600"}}},
	}
	for _, p := range posts {
		if code, _ := fx.do(t, "viewer-a", http.MethodPost, p.path, p.form); code != http.StatusForbidden {
			t.Errorf("viewer POST %s = %d, want 403", p.path, code)
		}
	}

	// The owner sees its own org and no other.
	code, body := fx.do(t, "owner-a", http.MethodGet, "/alerts", nil)
	if code != http.StatusOK {
		t.Fatalf("owner-a GET /alerts = %d, want 200", code)
	}
	if !strings.Contains(body, "a-hook") || strings.Contains(body, "b-hook") {
		t.Error("the alerts page must list the owner's channel and no other")
	}

	// Every foreign id or org answers 404 and mutates nothing.
	foreign := []struct {
		path string
		form url.Values
	}{
		{"/alerts/channels/save", url.Values{"org": {"client-b"}, "name": {"evil"}, "type": {"webhook"}, "webhook": {"https://evil.example"}}},
		{"/alerts/channels/save", url.Values{"org": {"client-a"}, "id": {itoa(chB)}, "name": {"hijack"}, "type": {"webhook"}, "webhook": {"https://evil.example"}}},
		{"/alerts/channels/delete", url.Values{"org": {"client-a"}, "id": {itoa(chB)}}},
		{"/alerts/channels/test", url.Values{"org": {"client-a"}, "id": {itoa(chB)}}},
		{"/alerts/rules/save", url.Values{"org": {"client-a"}, "id": {itoa(ruleB)}, "name": {"hijack"}, "type": {"new-issue"}}},
		{"/alerts/rules/delete", url.Values{"org": {"client-a"}, "id": {itoa(ruleB)}}},
		{"/alerts/rules/mute", url.Values{"org": {"client-a"}, "id": {itoa(ruleB)}, "seconds": {"3600"}}},
	}
	for _, p := range foreign {
		if code, _ := fx.do(t, "owner-a", http.MethodPost, p.path, p.form); code != http.StatusNotFound {
			t.Errorf("owner-a POST %s with a foreign id = %d, want 404", p.path, code)
		}
	}
	if row, err := fx.st.AlertChannel(id.orgB, chB); err != nil || row.Name != "b-hook" {
		t.Fatalf("client B's channel was mutated: %+v (%v)", row, err)
	}
	if rule, err := fx.st.AlertRule(id.orgB, ruleB); err != nil || rule.MutedUntil != 0 {
		t.Fatalf("client B's rule was mutated: %+v (%v)", rule, err)
	}
	if channels, _ := fx.st.ListAlertChannels(id.orgB); len(channels) != 1 {
		t.Fatalf("client B gained a channel: %+v", channels)
	}

	// Its own org still works.
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/alerts/rules/mute",
		url.Values{"org": {"client-a"}, "id": {itoa(chA)}, "seconds": {"3600"}}); code == http.StatusOK {
		t.Error("muting a channel id as a rule must not succeed silently")
	}
}
