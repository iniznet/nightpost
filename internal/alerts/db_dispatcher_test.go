package alerts

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// dbFixture builds two orgs with one project, one webhook channel and one
// new-issue rule each, both pointing at their own counting server.
type dbFixture struct {
	st             *store.Store
	orgA, orgB     int64
	ruleA, ruleB   int64
	hitsA, hitsB   *int64
	srvA, srvB     *httptest.Server
	channelA       int64
}

func newDBFixture(t *testing.T) *dbFixture {
	t.Helper()
	st := testStore(t)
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
	var hitsA, hitsB int64
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hitsA, 1)
		w.WriteHeader(http.StatusOK)
	}))
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hitsB, 1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srvA.Close)
	t.Cleanup(srvB.Close)

	chA, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: orgA, Name: "a-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"` + srvA.URL + `"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel a: %v", err)
	}
	chB, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: orgB, Name: "b-hook", Type: "webhook",
		ConfigJSON: `{"webhook":"` + srvB.URL + `"}`, Enabled: true})
	if err != nil {
		t.Fatalf("channel b: %v", err)
	}
	ruleA, err := st.UpsertAlertRule(store.AlertRule{OrgID: orgA, Name: "a-new", Type: "new-issue",
		ProjectsJSON: `["proj-a"]`, ChannelIDsJSON: `[` + itoaID(chA) + `]`, CooldownMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatalf("rule a: %v", err)
	}
	ruleB, err := st.UpsertAlertRule(store.AlertRule{OrgID: orgB, Name: "b-new", Type: "new-issue",
		ProjectsJSON: `["proj-b"]`, ChannelIDsJSON: `[` + itoaID(chB) + `]`, CooldownMinutes: 60, Enabled: true})
	if err != nil {
		t.Fatalf("rule b: %v", err)
	}
	if _, err := st.RecordError("proj-a", "AppError", "A exploded", "fp-a", "production", "error", nil); err != nil {
		t.Fatalf("issue a: %v", err)
	}
	return &dbFixture{st: st, orgA: orgA, orgB: orgB, ruleA: ruleA, ruleB: ruleB,
		hitsA: &hitsA, hitsB: &hitsB, srvA: srvA, srvB: srvB, channelA: chA}
}

// TestDBDispatcherKeepsOrgsApart is guard 2: an event in client A reaches A's
// channel and nothing else, and the history row lands in A's org only.
func TestDBDispatcherKeepsOrgsApart(t *testing.T) {
	fx := newDBFixture(t)
	d := NewDBDispatcher(fx.st, "", time.Minute)
	sent := d.Tick(time.Now())
	if len(sent) != 1 {
		t.Fatalf("sent %d events, want 1", len(sent))
	}
	if got := atomic.LoadInt64(fx.hitsA); got != 1 {
		t.Fatalf("client A's channel saw %d requests, want 1", got)
	}
	if got := atomic.LoadInt64(fx.hitsB); got != 0 {
		t.Fatalf("client B's channel saw %d requests, want 0", got)
	}
	rowsA, err := fx.st.AlertDeliveries(fx.orgA, 10)
	if err != nil {
		t.Fatalf("deliveries a: %v", err)
	}
	if len(rowsA) != 1 || rowsA[0].Status != store.AlertStatusSent || rowsA[0].ChannelName != "a-hook" {
		t.Fatalf("client A history = %+v, want one sent row for a-hook", rowsA)
	}
	rowsB, _ := fx.st.AlertDeliveries(fx.orgB, 10)
	if len(rowsB) != 0 {
		t.Fatalf("client B history = %+v, want none", rowsB)
	}
}

// TestMutedRuleSuppressesThenResumes is guard 3.
func TestMutedRuleSuppressesThenResumes(t *testing.T) {
	fx := newDBFixture(t)
	now := time.Now()
	if err := fx.st.SetAlertRuleMutedUntil(fx.orgA, fx.ruleA, now.Add(time.Hour).Unix()); err != nil {
		t.Fatalf("mute: %v", err)
	}
	d := NewDBDispatcher(fx.st, "", time.Minute)
	if sent := d.Tick(now); len(sent) != 0 {
		t.Fatalf("a muted rule sent %d events, want 0", len(sent))
	}
	if got := atomic.LoadInt64(fx.hitsA); got != 0 {
		t.Fatalf("a muted rule reached the channel %d times, want 0", got)
	}
	rows, _ := fx.st.AlertDeliveries(fx.orgA, 10)
	if len(rows) != 1 || rows[0].Status != store.AlertStatusSuppressed || rows[0].Detail != "muted" {
		t.Fatalf("history = %+v, want one suppressed/muted row", rows)
	}
	// The next tick must not write a second row for the same window.
	d.Tick(now.Add(2 * time.Minute))
	if rows, _ := fx.st.AlertDeliveries(fx.orgA, 10); len(rows) != 1 {
		t.Fatalf("a muted rule wrote %d rows in one window, want 1", len(rows))
	}
	// Unmuting delivers on the next tick: the suppressed row never started the
	// sent-cooldown.
	if err := fx.st.SetAlertRuleMutedUntil(fx.orgA, fx.ruleA, 0); err != nil {
		t.Fatalf("unmute: %v", err)
	}
	if sent := d.Tick(now.Add(3 * time.Minute)); len(sent) != 1 {
		t.Fatalf("after unmute sent %d events, want 1", len(sent))
	}
	if got := atomic.LoadInt64(fx.hitsA); got != 1 {
		t.Fatalf("after unmute the channel saw %d requests, want 1", got)
	}
}

// TestFailedSendRetriesWithoutBurningCap is guard 4 at the engine: a 500 records
// one sanitized failure, starts no cooldown, spends no cap and is retried.
func TestFailedSendRetriesWithoutBurningCap(t *testing.T) {
	st := testStore(t)
	org, err := st.CreateOrg("Client A", "client-a")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	if err := st.EnsureProject("proj-a"); err != nil {
		t.Fatalf("project: %v", err)
	}
	if err := st.AssignProjectToOrg("proj-a", org); err != nil {
		t.Fatalf("assign: %v", err)
	}
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer srv.Close()
	ch, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: org, Name: "broken", Type: "webhook",
		ConfigJSON: `{"webhook":"` + srv.URL + `"}`, HourlyCap: 1, Enabled: true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if _, err := st.UpsertAlertRule(store.AlertRule{OrgID: org, Name: "a-new", Type: "new-issue",
		ProjectsJSON: `["proj-a"]`, ChannelIDsJSON: `[` + itoaID(ch) + `]`, CooldownMinutes: 60, Enabled: true}); err != nil {
		t.Fatalf("rule: %v", err)
	}
	if _, err := st.RecordError("proj-a", "AppError", "A exploded", "fp-a", "production", "error", nil); err != nil {
		t.Fatalf("issue: %v", err)
	}
	now := time.Now()
	d := NewDBDispatcher(st, "", time.Minute)
	if sent := d.Tick(now); len(sent) != 0 {
		t.Fatalf("a failing channel reported %d sends, want 0", len(sent))
	}
	rows, _ := st.AlertDeliveries(org, 10)
	if len(rows) != 1 || rows[0].Status != store.AlertStatusFailed {
		t.Fatalf("history = %+v, want one failed row", rows)
	}
	if strings.Contains(rows[0].Detail, srv.URL) {
		t.Fatalf("failed detail leaked the webhook URL: %q", rows[0].Detail)
	}
	if last, _ := st.LastAlertSent("new-issue", "proj-a|fp-a"); last != 0 {
		t.Fatalf("a failure started a cooldown: %d", last)
	}
	if n, _ := st.ChannelAlertCount(itoaID(ch), 0); n != 0 {
		t.Fatalf("a failure burned the channel cap: %d", n)
	}
	// The next tick retries, even though a cap of 1 would have blocked a sent row.
	// (Version zero is the channel key the ledger stores.)
	d.Tick(now.Add(5 * time.Second))
	if got := atomic.LoadInt64(&hits); got < 2 {
		t.Fatalf("the failing channel saw %d attempts, want at least 2 (retry)", got)
	}
	if rows, _ := st.AlertDeliveries(org, 10); len(rows) != 1 {
		t.Fatalf("retries wrote %d failure rows, want 1 per minute", len(rows))
	}
}

// TestSanitizeErrorStripsURLs is guard 6's unit half.
func TestSanitizeErrorStripsURLs(t *testing.T) {
	err := fmt.Errorf("webhook: status 500: https://hooks.slack.com/services/T000/B000/SECRETTOKEN")
	out := SanitizeError(err)
	if strings.Contains(out, "SECRETTOKEN") || strings.Contains(out, "hooks.slack.com") {
		t.Fatalf("sanitized detail still carries the secret: %q", out)
	}
	if !strings.Contains(out, "<url redacted>") {
		t.Fatalf("sanitized detail = %q, want the redaction marker", out)
	}
	if got := SanitizeError(nil); got != "" {
		t.Fatalf("nil error sanitized to %q, want empty", got)
	}
}

// TestChannelSendsThroughTheRealSender is guard 5's sender half: the helper the
// web page calls is the same factory the dispatcher uses.
func TestChannelSendsThroughTheRealSender(t *testing.T) {
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := TestChannel(context.Background(), Channel{Type: "webhook", Webhook: srv.URL}); err != nil {
		t.Fatalf("test channel: %v", err)
	}
	if hits != 1 {
		t.Fatalf("the channel saw %d requests, want 1", hits)
	}
	if err := TestChannel(context.Background(), Channel{Type: "carrier-pigeon"}); err == nil {
		t.Fatal("an unknown channel type must fail the test send")
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	defer bad.Close()
	if err := TestChannel(context.Background(), Channel{Type: "webhook", Webhook: bad.URL}); err == nil {
		t.Fatal("a 500 must fail the test send")
	}
}

func itoaID(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
