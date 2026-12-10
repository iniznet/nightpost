package alerts

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// digestSetup builds one org with a project, an issue and an email channel whose
// SMTP host the caller supplies. The schedule is always due (Sunday 00:00 UTC) so
// a single tick is enough to exercise the whole path.
func digestSetup(t *testing.T, dir, smtpHost string) (*store.Store, int64, int64) {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "digest.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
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
	if _, err := st.RecordError("proj-a", "AppError", "Alpha exploded", "fp-a", "production", "error", nil); err != nil {
		t.Fatalf("issue: %v", err)
	}
	ch, err := st.UpsertAlertChannel(store.AlertChannel{OrgID: org, Name: "a-mail", Type: "email",
		ConfigJSON: `{"smtp_host":"` + smtpHost + `","from":"alerts@a.test","to":["ops@a.test"]}`,
		Enabled:    true})
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if err := st.SaveOrgDigestSettings(store.DigestSettings{OrgID: org, Enabled: true, ChannelID: ch,
		Weekday: 0, HourUTC: 0}); err != nil {
		t.Fatalf("settings: %v", err)
	}
	if err := st.SetSettingRaw(store.SettingAlertsBaseURL, "https://np.example"); err != nil {
		t.Fatalf("base url: %v", err)
	}
	return st, org, ch
}

// TestDigestSendsOncePerWeekAcrossRestarts is guard 2: the ISO-week row is the
// idempotency, so a second tick and a fresh process cannot duplicate a send.
func TestDigestSendsOncePerWeekAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	fake := newFakeSMTP(t)
	st, org, _ := digestSetup(t, dir, fake.ln.Addr().String())
	now := time.Now()

	d := NewDBDispatcher(st, "https://np.example", time.Minute)
	d.maybeSendDigests(now)
	select {
	case msg := <-fake.msgs:
		if !strings.Contains(msg, "Client A") {
			t.Fatalf("the digest is missing the org name:\n%s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the scheduled digest never reached SMTP")
	}
	week := store.ISOWeekKey(now)
	run, err := st.DigestRun(org, week)
	if err != nil || run == nil {
		t.Fatalf("run row: %+v (%v)", run, err)
	}
	if run.Status != store.DigestSent {
		t.Fatalf("run status = %q, want sent", run.Status)
	}

	// A second tick in the same process sends nothing.
	d.maybeSendDigests(now.Add(time.Minute))

	// A fresh process (store reopened) sends nothing either.
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2, err := store.Open(filepath.Join(dir, "digest.db"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	d2 := NewDBDispatcher(st2, "https://np.example", time.Minute)
	d2.maybeSendDigests(now.Add(2 * time.Minute))
	select {
	case msg := <-fake.msgs:
		t.Fatalf("a duplicate digest was sent after a restart:\n%s", msg)
	case <-time.After(300 * time.Millisecond):
	}
	if run, _ := st2.DigestRun(org, week); run.Attempts != 1 {
		t.Fatalf("attempts = %d after two ticks, want 1", run.Attempts)
	}
}

// TestDigestFailureRetriesThenSucceeds is guard 3: a refused SMTP connection
// records a sanitized failure, burns no channel cap, retries, then sends once.
func TestDigestFailureRetriesThenSucceeds(t *testing.T) {
	dir := t.TempDir()
	st, org, chID := digestSetup(t, dir, "127.0.0.1:1")
	now := time.Now()
	d := NewDBDispatcher(st, "https://np.example", time.Minute)
	d.maybeSendDigests(now)

	week := store.ISOWeekKey(now)
	run, err := st.DigestRun(org, week)
	if err != nil || run == nil {
		t.Fatalf("run row: %+v (%v)", run, err)
	}
	if run.Status != store.DigestFailed {
		t.Fatalf("status = %q, want failed", run.Status)
	}
	rows, err := st.AlertDeliveries(org, 10)
	if err != nil {
		t.Fatalf("deliveries: %v", err)
	}
	if len(rows) != 1 || rows[0].Rule != "weekly_digest" || rows[0].Status != store.AlertStatusFailed {
		t.Fatalf("ledger = %+v, want one failed weekly_digest row", rows)
	}
	if n, _ := st.ChannelAlertCount(rows[0].Channel, 0); n != 0 {
		t.Fatalf("a failed digest burned the channel cap: %d", n)
	}

	// Point the channel at a working relay; the next tick retries and succeeds.
	fake := newFakeSMTP(t)
	row, err := st.AlertChannel(org, chID)
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	if _, err := st.UpsertAlertChannel(store.AlertChannel{ID: chID, OrgID: org, Name: row.Name, Type: "email",
		ConfigJSON: `{"smtp_host":"` + fake.ln.Addr().String() + `","from":"alerts@a.test","to":["ops@a.test"]}`,
		Enabled:    true}); err != nil {
		t.Fatalf("repoint: %v", err)
	}
	d.maybeSendDigests(now.Add(time.Minute))
	select {
	case msg := <-fake.msgs:
		if !strings.Contains(msg, "weekly health") {
			t.Fatalf("the retried digest looks wrong:\n%s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the retried digest never reached SMTP")
	}
	if run, _ := st.DigestRun(org, week); run.Status != store.DigestSent || run.Attempts != 2 {
		t.Fatalf("run after retry = %+v, want sent on attempt 2", run)
	}

	// A third tick must not send again.
	d.maybeSendDigests(now.Add(2 * time.Minute))
	select {
	case <-fake.msgs:
		t.Fatal("a sent week was retried")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestRenderDigestLinksAndQuietState is guard 5's rendering half.
func TestRenderDigestLinksAndQuietState(t *testing.T) {
	d := store.WeeklyDigest{
		OrgName: "Client <A>", From: time.Now().Add(-7 * 24 * time.Hour), To: time.Now(),
		Errors: 12, PriorErrors: 6, OpenIssues: 3, NewIssues: 2, Requests: 40, MissedJobs: 1,
		TopIssues: []store.DigestIssue{{ID: 7, Project: "proj-a", Title: "Boom <b>", Level: "error", Count: 9}},
	}
	subject, plain, htmlBody := RenderDigest(d, "https://np.example/")
	if !strings.Contains(subject, "Client") {
		t.Fatalf("subject = %q", subject)
	}
	if !strings.Contains(plain, "https://np.example/digest") {
		t.Fatalf("plain part is missing the digest link:\n%s", plain)
	}
	if !strings.Contains(htmlBody, "https://np.example/issues/7") {
		t.Fatalf("html part is missing the issue link")
	}
	if strings.Contains(htmlBody, "Boom <b>") {
		t.Fatal("the html part did not escape the issue title")
	}

	nolink, _, _ := RenderDigest(d, "")
	if strings.Contains(nolink, "http") {
		t.Fatalf("an empty base URL must render no links:\n%s", nolink)
	}

	quiet := store.WeeklyDigest{OrgName: "Quiet Co", From: d.From, To: d.To, Quiet: true,
		Projects: []store.DigestProject{{Key: "never", Quiet: true}}}
	_, qPlain, qHTML := RenderDigest(quiet, "https://np.example")
	if !strings.Contains(qPlain, "Nothing happened") || !strings.Contains(qHTML, "Nothing happened") {
		t.Fatal("a quiet week must say so in both parts")
	}
}

// TestSendMultipartShape is guard 5's message half: a real multipart/alternative
// message, header injection stripped, both parts present.
func TestSendMultipartShape(t *testing.T) {
	fake := newFakeSMTP(t)
	mailer := &Email{Cfg: Channel{
		ID: "a-mail", Type: "email", SMTPHost: fake.ln.Addr().String(),
		From: "alerts@a.test\r\nBcc: evil@x.test", To: []string{"ops@a.test"},
	}}
	err := mailer.SendMultipart("Weekly\r\nBcc: evil@x.test", "plain body", "<p>html body</p>",
		[]string{"ops@a.test\r\nBcc: evil@x.test"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case msg := <-fake.msgs:
		for _, want := range []string{"multipart/alternative", "text/plain", "text/html", "boundary="} {
			if !strings.Contains(msg, want) {
				t.Fatalf("message is missing %q:\n%s", want, msg)
			}
		}
		// The invariant is that a header cannot START on a new line. The injected
		// text may survive inside a value; it must never become its own header.
		if strings.Contains(msg, "\r\nBcc:") || strings.Contains(msg, "\nBcc:") {
			t.Fatalf("header injection survived:\n%s", msg)
		}
		// The header block is exactly From/To/Subject/MIME-Version/Content-Type, in
		// that order: nothing was injected between them.
		head := strings.SplitN(msg, "\r\n\r\n", 2)[0]
		lines := strings.Split(head, "\r\n")
		if len(lines) != 5 || !strings.HasPrefix(lines[0], "From: ") ||
			!strings.HasPrefix(lines[1], "To: ") || !strings.HasPrefix(lines[2], "Subject: ") ||
			lines[3] != "MIME-Version: 1.0" {
			t.Fatalf("header block = %q, want the five canonical lines", head)
		}
		if !strings.Contains(msg, "plain body") {
			t.Fatalf("the plain part is missing (or unquoted):\n%s", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no message reached the SMTP server")
	}
}
