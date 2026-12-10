package store

import (
	"strings"
	"testing"
	"time"
)

// digestFixture seeds two orgs, each with one project and its own telemetry.
func digestFixture(t *testing.T) (*Store, int64, int64) {
	t.Helper()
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
	if _, err := st.RecordError("proj-a", "AppError", "Alpha exploded", "fp-a", "production", "error", nil); err != nil {
		t.Fatalf("issue a: %v", err)
	}
	if _, err := st.RecordError("proj-b", "AppError", "Beta exploded", "fp-b", "production", "error", nil); err != nil {
		t.Fatalf("issue b: %v", err)
	}
	if err := st.RecordRelease("proj-a", "v1.2.0", "production"); err != nil {
		t.Fatalf("release a: %v", err)
	}
	if err := st.RecordRelease("proj-b", "v9.9.9", "production"); err != nil {
		t.Fatalf("release b: %v", err)
	}
	return st, orgA, orgB
}

// TestWeeklyDigestIsOrgScoped is guard 1: the aggregator carries one org and
// nothing else, whatever the other tenant recorded.
func TestWeeklyDigestIsOrgScoped(t *testing.T) {
	st, orgA, orgB := digestFixture(t)
	dg, err := st.BuildWeeklyDigest(orgA, time.Now())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if dg.OrgName != "Client A" {
		t.Fatalf("org name = %q, want Client A", dg.OrgName)
	}
	if len(dg.Projects) != 1 || dg.Projects[0].Key != "proj-a" {
		t.Fatalf("projects = %+v, want only proj-a", dg.Projects)
	}
	for _, is := range dg.TopIssues {
		if is.Project != "proj-a" || strings.Contains(is.Title, "Beta") {
			t.Fatalf("client B leaked into the digest: %+v", is)
		}
	}
	for _, r := range dg.Shipped {
		if r.Project != "proj-a" || strings.Contains(r.Version, "9.9.9") {
			t.Fatalf("client B's release leaked: %+v", r)
		}
	}
	if dg.Releases != 1 {
		t.Fatalf("releases = %d, want 1 (only client A's)", dg.Releases)
	}

	// The other tenant's digest is not a mirror of this one.
	dgB, err := st.BuildWeeklyDigest(orgB, time.Now())
	if err != nil {
		t.Fatalf("build b: %v", err)
	}
	for _, p := range dgB.Projects {
		if p.Key == "proj-a" {
			t.Fatal("client A's project appeared in client B's digest")
		}
	}
}

// TestWeeklyDigestQuietProject is guard 4: a project with no telemetry is named as
// quiet, never rendered as a blank row or a NaN.
func TestWeeklyDigestQuietProject(t *testing.T) {
	st := newTestStore(t)
	org, err := st.CreateOrg("Silent", "silent")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	if err := st.EnsureProject("never-reported"); err != nil {
		t.Fatalf("project: %v", err)
	}
	if err := st.AssignProjectToOrg("never-reported", org); err != nil {
		t.Fatalf("assign: %v", err)
	}
	dg, err := st.BuildWeeklyDigest(org, time.Now())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if !dg.Quiet {
		t.Fatal("an org with no events must report Quiet")
	}
	if len(dg.Projects) != 1 || !dg.Projects[0].Quiet {
		t.Fatalf("projects = %+v, want one quiet project", dg.Projects)
	}
	if dg.Errors != 0 || dg.Requests != 0 || dg.SlowestP95 != 0 {
		t.Fatalf("quiet digest carries invented numbers: %+v", dg)
	}

	// An org with no project at all is quiet too, not a crash.
	empty, err := st.CreateOrg("Empty", "empty")
	if err != nil {
		t.Fatalf("org: %v", err)
	}
	dg2, err := st.BuildWeeklyDigest(empty, time.Now())
	if err != nil {
		t.Fatalf("empty build: %v", err)
	}
	if !dg2.Quiet || len(dg2.Projects) != 0 {
		t.Fatalf("empty org digest = %+v, want quiet with no projects", dg2)
	}
}

// TestDigestSettingsValidateChannelAndRecipients is guard 6.
func TestDigestSettingsValidateChannelAndRecipients(t *testing.T) {
	st, orgA, orgB := digestFixture(t)
	emailB, err := st.UpsertAlertChannel(AlertChannel{OrgID: orgB, Name: "b-mail", Type: "email",
		ConfigJSON: `{"smtp_host":"127.0.0.1:25","from":"a@b.c","to":["x@y.z"]}`, Enabled: true})
	if err != nil {
		t.Fatalf("email b: %v", err)
	}
	slackA, err := st.UpsertAlertChannel(AlertChannel{OrgID: orgA, Name: "a-slack", Type: "slack",
		ConfigJSON: `{"webhook":"https://a.example/hook"}`, Enabled: true})
	if err != nil {
		t.Fatalf("slack a: %v", err)
	}
	emailA, err := st.UpsertAlertChannel(AlertChannel{OrgID: orgA, Name: "a-mail", Type: "email",
		ConfigJSON: `{"smtp_host":"127.0.0.1:25","from":"a@b.c","to":["x@y.z"]}`, Enabled: true})
	if err != nil {
		t.Fatalf("email a: %v", err)
	}

	cases := []struct {
		name string
		d    DigestSettings
	}{
		{"another org's channel", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailB, Weekday: 1, HourUTC: 8}},
		{"a slack channel", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: slackA, Weekday: 1, HourUTC: 8}},
		{"a newline in a recipient", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailA, Recipients: "a@b.c\r\nBcc: evil@x.y", Weekday: 1, HourUTC: 8}},
		{"a non-address recipient", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailA, Recipients: "not-an-address", Weekday: 1, HourUTC: 8}},
		{"a bad weekday", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailA, Weekday: 9, HourUTC: 8}},
		{"a bad hour", DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailA, Weekday: 1, HourUTC: 24}},
	}
	for _, c := range cases {
		if err := st.SaveOrgDigestSettings(c.d); err == nil {
			t.Errorf("saving %s must be refused", c.name)
		}
	}
	if err := st.SaveOrgDigestSettings(DigestSettings{OrgID: orgA, Enabled: true, ChannelID: emailA,
		Recipients: "ops@example.com", Weekday: 1, HourUTC: 8}); err != nil {
		t.Fatalf("a valid schedule was refused: %v", err)
	}
	d, err := st.OrgDigestSettings(orgA)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !d.Enabled || d.ChannelID != emailA || d.Weekday != 1 || d.HourUTC != 8 {
		t.Fatalf("settings = %+v", d)
	}
}

// TestDigestRunRetention is guard 8: old weeks are pruned, the running week is not.
func TestDigestRunRetention(t *testing.T) {
	st := newTestStore(t)
	now := time.Now()
	week := ISOWeekKey(now)
	old := "2020-W01"
	for _, orgID := range []int64{1, 2} {
		if ok, err := st.ClaimDigestRun(orgID, old, now.AddDate(-1, 0, 0), 3, time.Minute); err != nil || !ok {
			t.Fatalf("claim old org %d: %v %v", orgID, ok, err)
		}
		if err := st.FinishDigestRun(orgID, old, DigestSent, "", now.AddDate(-1, 0, 0)); err != nil {
			t.Fatalf("finish old org %d: %v", orgID, err)
		}
	}
	if ok, err := st.ClaimDigestRun(1, week, now, 3, time.Minute); err != nil || !ok {
		t.Fatalf("claim current: %v %v", ok, err)
	}

	n, err := st.PruneDigestRuns(week, now.AddDate(0, 0, -14).Unix(), 100)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if n != 2 {
		t.Fatalf("pruned %d rows, want the two old-org rows", n)
	}
	if run, err := st.DigestRun(1, week); err != nil || run == nil {
		t.Fatalf("the current week's row must survive retention: %+v (%v)", run, err)
	}
	if run, _ := st.DigestRun(1, old); run != nil {
		t.Fatal("an old week survived retention")
	}
}
