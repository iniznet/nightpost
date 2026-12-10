package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// TestDigestPageIsOrgScoped is guard 7: a viewer may READ their own digest and
// nothing else. The config form and the send button exist only for a writer, and
// a foreign org is 404 before any content renders.
func TestDigestPageIsOrgScoped(t *testing.T) {
	fx := openTenancyServer(t)
	id := fx.ids

	code, body := fx.do(t, "viewer-a", http.MethodGet, "/digest", nil)
	if code != http.StatusOK {
		t.Fatalf("viewer GET /digest = %d, want 200", code)
	}
	if !strings.Contains(body, "Client A") {
		t.Error("the viewer's digest must name its own org")
	}
	if strings.Contains(body, "Client B") || strings.Contains(body, "proj-b") {
		t.Error("the viewer's digest leaked another tenant")
	}
	if strings.Contains(body, "action=\"/digest/settings\"") || strings.Contains(body, "action=\"/digest/send\"") {
		t.Error("a viewer must not render the digest config or send forms")
	}

	if code, _ := fx.do(t, "viewer-a", http.MethodGet, "/digest?"+url.Values{"org": {"client-b"}}.Encode(), nil); code != http.StatusNotFound {
		t.Errorf("viewer GET /digest?org=client-b = %d, want 404", code)
	}
	for _, path := range []string{"/digest/settings", "/digest/send"} {
		if code, _ := fx.do(t, "viewer-a", http.MethodPost, path, url.Values{"org": {"client-a"}}); code != http.StatusForbidden {
			t.Errorf("viewer POST %s = %d, want 403", path, code)
		}
	}

	// The owner keeps the forms and can save; a foreign org is refused.
	code, body = fx.do(t, "owner-a", http.MethodGet, "/digest", nil)
	if code != http.StatusOK {
		t.Fatalf("owner GET /digest = %d, want 200", code)
	}
	if !strings.Contains(body, "action=\"/digest/settings\"") {
		t.Error("an owner must render the digest config form")
	}
	if strings.Contains(body, "action=\"/digest/send\"") == false {
		t.Error("an owner must render the send-now button")
	}

	chA, err := fx.st.UpsertAlertChannel(store.AlertChannel{OrgID: id.orgA, Name: "a-mail", Type: "email",
		ConfigJSON: `{"smtp_host":"127.0.0.1:1","from":"alerts@a.test","to":["ops@a.test"]}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	code, body = fx.do(t, "owner-a", http.MethodPost, "/digest/settings", url.Values{
		"org": { "client-a" }, "enabled": {"1"}, "channel_id": {fmt.Sprintf("%d", chA)},
		"weekday": {"1"}, "hour_utc": {"8"},
	})
	if code != http.StatusOK {
		t.Fatalf("owner saving its own digest settings = %d, want 200", code)
	}
	saved, err := fx.st.OrgDigestSettings(id.orgA)
	if err != nil || !saved.Enabled || saved.ChannelID != chA {
		t.Fatalf("settings = %+v (%v), want enabled on channel %d", saved, err, chA)
	}
	if strings.Contains(body, "Client B") {
		t.Error("the owner's page leaked another tenant after a save")
	}

	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/digest/settings", url.Values{
		"org": {"client-b"}, "enabled": {"1"}, "channel_id": {fmt.Sprintf("%d", chA)}, "weekday": {"1"}, "hour_utc": {"8"},
	}); code != http.StatusNotFound {
		t.Errorf("owner saving client B's digest = %d, want 404", code)
	}
	if code, _ := fx.do(t, "owner-a", http.MethodPost, "/digest/send", url.Values{"org": {"client-b"}}); code != http.StatusNotFound {
		t.Errorf("owner sending client B's digest = %d, want 404", code)
	}

	// Send now reaches SMTP (here, a refused port) and records the failure rather
	// than pretending it worked.
	code, body = fx.do(t, "owner-a", http.MethodPost, "/digest/send", url.Values{"org": {"client-a"}})
	if code != http.StatusOK {
		t.Fatalf("owner send now = %d, want 200 with the error rendered", code)
	}
	if !strings.Contains(body, "Digest send failed") {
		t.Fatal("a failed send must say so on the page")
	}
	rows, err := fx.st.AlertDeliveries(id.orgA, 5)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Rule == "weekly_digest" && row.Status == store.AlertStatusFailed {
			found = true
		}
	}
	if !found {
		t.Fatal("a failed digest send must leave a failed weekly_digest row")
	}
}
