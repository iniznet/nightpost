package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

func alertsMux(t *testing.T) (*http.ServeMux, *store.Store) {
	t.Helper()
	st := openKeysStore(t)
	mux := http.NewServeMux()
	Register(mux, st, nil, nil)
	return mux, st
}

func doForm(mux *http.ServeMux, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestAlertsPageMasksSecrets is guard 6: the page renders the channel's identity
// and never its secret, in the list and in the edit state alike.
func TestAlertsPageMasksSecrets(t *testing.T) {
	mux, st := alertsMux(t)
	if err := st.EnsureProject("alpha"); err != nil {
		t.Fatalf("project: %v", err)
	}
	secret := "https://hooks.example/services/T000/B000/SECRET-WEBHOOK"
	chID, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: store.DefaultOrgID, Name: "ops-hook",
		Type: "webhook", ConfigJSON: fmt.Sprintf(`{"webhook":%q}`, secret), Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if _, err := st.UpsertAlertRule(store.AlertRule{OrgID: store.DefaultOrgID, Name: "alpha-new", Type: "new-issue",
		ProjectsJSON: `["alpha"]`, ChannelIDsJSON: fmt.Sprintf(`[%d]`, chID), CooldownMinutes: 60, Enabled: true}); err != nil {
		t.Fatalf("rule: %v", err)
	}

	for _, path := range []string{"/alerts", fmt.Sprintf("/alerts?edit=channel:%d", chID), "/alerts?edit=rule:1"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		body := rec.Body.String()
		if strings.Contains(body, "SECRET-WEBHOOK") {
			t.Fatalf("GET %s rendered the raw webhook", path)
		}
		if !strings.Contains(body, "ops-hook") || !strings.Contains(body, "alpha-new") {
			t.Fatalf("GET %s is missing the channel or the rule", path)
		}
		if !strings.Contains(body, "••••") {
			t.Fatalf("GET %s is missing the masked hint", path)
		}
	}
}

// TestAlertChannelTestFireRecordsDelivery is guard 5: the button runs the real
// sender and records the outcome.
func TestAlertChannelTestFireRecordsDelivery(t *testing.T) {
	mux, st := alertsMux(t)
	orgs, err := st.ListOrgs()
	if err != nil || len(orgs) == 0 {
		t.Fatalf("orgs: %v", err)
	}
	slug := orgs[0].Slug

	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	okID, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: store.DefaultOrgID, Name: "live", Type: "webhook",
		ConfigJSON: fmt.Sprintf(`{"webhook":%q}`, srv.URL), Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	rec := doForm(mux, "/alerts/channels/test", url.Values{"org": {slug}, "id": {itoa(okID)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("test fire = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Test sent to live") {
		t.Fatalf("test fire did not confirm: %s", firstLine(rec.Body.String()))
	}
	if hits != 1 {
		t.Fatalf("the sender was called %d times, want 1", hits)
	}
	rows, err := st.AlertDeliveries(store.DefaultOrgID, 10)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if len(rows) != 1 || rows[0].Status != store.AlertStatusSent || rows[0].Rule != "test" {
		t.Fatalf("history = %+v, want one sent test row", rows)
	}

	// The failure path stores the outcome with a sanitized detail.
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer bad.Close()
	badID, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: store.DefaultOrgID, Name: "broken", Type: "webhook",
		ConfigJSON: fmt.Sprintf(`{"webhook":%q}`, bad.URL), Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	rec = doForm(mux, "/alerts/channels/test", url.Values{"org": {slug}, "id": {itoa(badID)}})
	if rec.Code != http.StatusOK {
		t.Fatalf("failing test fire = %d, want 200 (the page renders the error)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Test failed") {
		t.Fatal("a failing test fire must say so")
	}
	rows, _ = st.AlertDeliveries(store.DefaultOrgID, 10)
	if len(rows) != 2 || rows[0].Status != store.AlertStatusFailed {
		t.Fatalf("history = %+v, want the failed row newest", rows)
	}
	if strings.Contains(rows[0].Detail, bad.URL) {
		t.Fatalf("the stored detail leaked the webhook URL: %q", rows[0].Detail)
	}
	if strings.Contains(rec.Body.String(), bad.URL) {
		t.Fatal("the rendered error leaked the webhook URL")
	}
}

// TestAlertChannelSaveKeepsSecrets: a blank secret field preserves the stored
// value, so an operator can rename a channel without re-pasting its token.
func TestAlertChannelSaveKeepsSecrets(t *testing.T) {
	mux, st := alertsMux(t)
	orgs, _ := st.ListOrgs()
	slug := orgs[0].Slug
	secret := "https://hooks.example/services/T/SECRET"
	id, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: store.DefaultOrgID, Name: "ops", Type: "webhook",
		ConfigJSON: fmt.Sprintf(`{"webhook":%q}`, secret), Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	rec := doForm(mux, "/alerts/channels/save", url.Values{
		"org": {slug}, "id": {itoa(id)}, "name": {"ops-renamed"}, "type": {"webhook"},
		"webhook": {""}, "enabled": {"1"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("save = %d, want 200", rec.Code)
	}
	row, err := st.AlertChannel(store.DefaultOrgID, id)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if row.Name != "ops-renamed" {
		t.Fatalf("name = %q, want the rename", row.Name)
	}
	if !strings.Contains(row.ConfigJSON, "SECRET") {
		t.Fatal("a blank secret field must keep the stored webhook")
	}
	if strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatal("the page rendered the stored secret after a save")
	}
}
