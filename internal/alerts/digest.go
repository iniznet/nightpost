package alerts

import (
	"context"
	"fmt"
	"html"
	"log"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// The weekly digest: one email per enabled org per ISO week, plus the printable
// preview the web page renders from the same data. The renderer is pure so the
// email and the page cannot disagree.

// RenderDigest returns the subject, the plain part and the HTML part.
//
// Every list is capped by BuildWeeklyDigest (five rows), and the HTML keeps inline
// styles only, so the message stays far under the SMTP exchange deadline.
func RenderDigest(d store.WeeklyDigest, baseURL string) (subject, plain, htmlBody string) {
	from := d.From.UTC().Format("2 Jan")
	to := d.To.UTC().Format("2 Jan 2006")
	subject = fmt.Sprintf("%s weekly health: %d errors, %d open issues (%s – %s)",
		firstNonEmpty(d.OrgName, "Your service"), d.Errors, d.OpenIssues, from, to)

	var p strings.Builder
	fmt.Fprintf(&p, "%s — weekly health digest\n%s to %s (UTC)\n\n", firstNonEmpty(d.OrgName, "Your service"), from, to)
	if d.Quiet {
		p.WriteString("Nothing happened this week: no errors, logs or requests were recorded for your projects.\n")
		if len(d.Projects) > 0 {
			p.WriteString("\nProjects watched: " + projectList(d.Projects) + "\n")
		}
		writeFooter(&p, baseURL, d)
		return subject, p.String(), htmlShell(d, baseURL, true)
	}

	fmt.Fprintf(&p, "Errors: %d (%s vs the week before)\n", d.Errors, delta(d.Errors, d.PriorErrors))
	fmt.Fprintf(&p, "Open issues: %d (%d new this week)\n", d.OpenIssues, d.NewIssues)
	fmt.Fprintf(&p, "Requests sampled: %d\n", d.Requests)
	if d.SlowestP95 > 0 {
		fmt.Fprintf(&p, "Slowest journey p95: %.0f ms\n", d.SlowestP95)
	}
	fmt.Fprintf(&p, "Missed scheduled jobs: %d\n", d.MissedJobs)
	fmt.Fprintf(&p, "Releases shipped: %d\n\n", d.Releases)

	if len(d.TopIssues) > 0 {
		p.WriteString("Loudest issues\n")
		for _, is := range d.TopIssues {
			fmt.Fprintf(&p, "  - [%s] %s (%d events, %s)\n", is.Project, clampText(is.Title, 90), is.Count, is.Level)
		}
		p.WriteString("\n")
	}
	if len(d.Resolved) > 0 {
		p.WriteString("Resolved this week\n")
		for _, r := range d.Resolved {
			if r.Note != "" {
				fmt.Fprintf(&p, "  - [%s] %s — %s\n", r.Project, clampText(r.Title, 70), clampText(r.Note, 140))
			} else {
				fmt.Fprintf(&p, "  - [%s] %s\n", r.Project, clampText(r.Title, 70))
			}
		}
		p.WriteString("\n")
	}
	if len(d.Journeys) > 0 {
		p.WriteString("Slowest journeys\n")
		for _, j := range d.Journeys {
			fmt.Fprintf(&p, "  - [%s] %s — p95 %.0f ms over %d hops\n", j.Project, clampText(j.Pattern, 80), j.P95Ms, j.Hops)
		}
		p.WriteString("\n")
	}
	if len(d.Missed) > 0 {
		p.WriteString("Missed jobs\n")
		for _, m := range d.Missed {
			fmt.Fprintf(&p, "  - [%s] %s (%s)\n", m.Project, clampText(m.Name, 80), m.Kind)
		}
		p.WriteString("\n")
	}
	if len(d.Shipped) > 0 {
		p.WriteString("Releases\n")
		for _, r := range d.Shipped {
			line := fmt.Sprintf("  - [%s] %s", r.Project, r.Version)
			if r.CrashFree != "" {
				line += " — " + r.CrashFree + " crash-free"
			}
			p.WriteString(line + "\n")
		}
		p.WriteString("\n")
	}
	writeFooter(&p, baseURL, d)
	return subject, p.String(), htmlShell(d, baseURL, false)
}

func writeFooter(p *strings.Builder, baseURL string, d store.WeeklyDigest) {
	if baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/"); baseURL != "" {
		p.WriteString("Open the dashboard: " + baseURL + "/\n")
		p.WriteString("Printable digest: " + baseURL + "/digest\n")
	} else {
		p.WriteString("Open your nightpost dashboard and choose Alerts → Weekly digest for the printable view.\n")
	}
	p.WriteString("\npowered by Nightpost\n")
}

// htmlShell renders the same digest as a compact inline-styled table layout. It
// is intentionally plain: an executive reads it in a mail client that strips
// stylesheets, and a digest that renders wrong is worse than none.
func htmlShell(d store.WeeklyDigest, baseURL string, quiet bool) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	link := func(path string) string {
		if baseURL == "" {
			return ""
		}
		return baseURL + path
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><html><body style="margin:0;padding:0;background:#f6f6f4;font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;color:#1b1b1a">`)
	b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f6f6f4"><tr><td align="center" style="padding:24px 12px">`)
	b.WriteString(`<table role="presentation" width="640" cellpadding="0" cellspacing="0" style="background:#ffffff;border:1px solid #e2e2dd;border-radius:8px"><tr><td style="padding:24px">`)
	fmt.Fprintf(&b, `<h1 style="margin:0 0 4px;font-size:20px">%s</h1>`, html.EscapeString(firstNonEmpty(d.OrgName, "Your service")))
	fmt.Fprintf(&b, `<p style="margin:0 0 20px;color:#6b6b66;font-size:13px">Weekly health · %s – %s (UTC)</p>`,
		html.EscapeString(d.From.UTC().Format("2 Jan")), html.EscapeString(d.To.UTC().Format("2 Jan 2006")))

	if quiet {
		b.WriteString(`<p style="margin:0 0 16px;font-size:15px"><b>Nothing happened this week.</b> No errors, logs or requests were recorded for your projects.</p>`)
		if len(d.Projects) > 0 {
			fmt.Fprintf(&b, `<p style="margin:0 0 16px;color:#6b6b66;font-size:13px">Projects watched: %s</p>`, html.EscapeString(projectList(d.Projects)))
		}
	} else {
		b.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="margin:0 0 20px">`)
		b.WriteString(`<tr>`)
		cell := func(label, value, note string) {
			fmt.Fprintf(&b, `<td style="padding:0 12px 0 0;vertical-align:top"><div style="font-size:11px;letter-spacing:.06em;text-transform:uppercase;color:#6b6b66">%s</div><div style="font-size:22px;font-weight:600">%s</div><div style="font-size:12px;color:#6b6b66">%s</div></td>`, html.EscapeString(label), html.EscapeString(value), html.EscapeString(note))
		}
		cell("Errors", fmt.Sprintf("%d", d.Errors), delta(d.Errors, d.PriorErrors)+" vs last week")
		cell("Open issues", fmt.Sprintf("%d", d.OpenIssues), fmt.Sprintf("%d new", d.NewIssues))
		cell("Requests", fmt.Sprintf("%d", d.Requests), fmt.Sprintf("%d releases", d.Releases))
		cell("Missed jobs", fmt.Sprintf("%d", d.MissedJobs), "scheduled runs")
		b.WriteString(`</tr></table>`)

		if len(d.TopIssues) > 0 {
			b.WriteString(`<h2 style="margin:0 0 8px;font-size:15px">Loudest issues</h2><table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="margin:0 0 20px;font-size:13px">`)
			for _, is := range d.TopIssues {
				b.WriteString(`<tr><td style="padding:6px 0;border-bottom:1px solid #eeeee9">`)
				title := html.EscapeString(clampText(is.Title, 110))
				if u := link(fmt.Sprintf("/issues/%d", is.ID)); u != "" {
					fmt.Fprintf(&b, `<a href="%s" style="color:#1b1b1a;text-decoration:none">%s</a>`, html.EscapeString(u), title)
				} else {
					b.WriteString(title)
				}
				fmt.Fprintf(&b, ` <span style="color:#6b6b66">· %s · %d</span></td></tr>`, html.EscapeString(is.Project), is.Count)
			}
			b.WriteString(`</table>`)
		}

		if len(d.Resolved) > 0 {
			b.WriteString(`<h2 style="margin:0 0 8px;font-size:15px">Resolved this week</h2><ul style="margin:0 0 20px;padding-left:18px;font-size:13px">`)
			for _, r := range d.Resolved {
				if r.Note != "" {
					fmt.Fprintf(&b, `<li>%s <span style="color:#6b6b66">· %s · %s</span></li>`, html.EscapeString(clampText(r.Title, 70)), html.EscapeString(r.Project), html.EscapeString(clampText(r.Note, 140)))
				} else {
					fmt.Fprintf(&b, `<li>%s <span style="color:#6b6b66">· %s</span></li>`, html.EscapeString(clampText(r.Title, 70)), html.EscapeString(r.Project))
				}
			}
			b.WriteString(`</ul>`)
		}

		if len(d.Journeys) > 0 {
			b.WriteString(`<h2 style="margin:0 0 8px;font-size:15px">Slowest journeys</h2><table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="margin:0 0 20px;font-size:13px">`)
			for _, j := range d.Journeys {
				fmt.Fprintf(&b, `<tr><td style="padding:6px 0;border-bottom:1px solid #eeeee9">%s <span style="color:#6b6b66">· %s · %d hops</span></td><td align="right" style="padding:6px 0;border-bottom:1px solid #eeeee9">%.0f ms</td></tr>`,
					html.EscapeString(clampText(j.Pattern, 90)), html.EscapeString(j.Project), j.Hops, j.P95Ms)
			}
			b.WriteString(`</table>`)
		}

		if len(d.Missed) > 0 {
			b.WriteString(`<h2 style="margin:0 0 8px;font-size:15px">Missed jobs</h2><ul style="margin:0 0 20px;padding-left:18px;font-size:13px">`)
			for _, m := range d.Missed {
				fmt.Fprintf(&b, `<li>%s <span style="color:#6b6b66">· %s · %s</span></li>`, html.EscapeString(clampText(m.Name, 80)), html.EscapeString(m.Project), html.EscapeString(m.Kind))
			}
			b.WriteString(`</ul>`)
		}

		if len(d.Shipped) > 0 {
			b.WriteString(`<h2 style="margin:0 0 8px;font-size:15px">Releases</h2><ul style="margin:0 0 20px;padding-left:18px;font-size:13px">`)
			for _, r := range d.Shipped {
				note := ""
				if r.CrashFree != "" {
					note = " · " + r.CrashFree + " crash-free"
				}
				fmt.Fprintf(&b, `<li>%s <span style="color:#6b6b66">· %s%s</span></li>`, html.EscapeString(r.Version), html.EscapeString(r.Project), html.EscapeString(note))
			}
			b.WriteString(`</ul>`)
		}
	}

	b.WriteString(`<p style="margin:20px 0 0;font-size:12px;color:#6b6b66">`)
	if u := link("/digest"); u != "" {
		fmt.Fprintf(&b, `<a href="%s" style="color:#4a4a45">Printable digest</a> · `, html.EscapeString(u))
	}
	b.WriteString(`powered by Nightpost</p>`)
	b.WriteString(`</td></tr></table></td></tr></table></body></html>`)
	return b.String()
}

func projectList(rows []store.DigestProject) string {
	keys := make([]string, 0, len(rows))
	for _, p := range rows {
		keys = append(keys, p.Key)
	}
	return strings.Join(keys, ", ")
}

func delta(now, prior int64) string {
	if prior == 0 {
		if now == 0 {
			return "flat"
		}
		return "new"
	}
	pct := float64(now-prior) / float64(prior) * 100
	return fmt.Sprintf("%+.0f%%", pct)
}

func clampText(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// SendDigest builds, renders and sends one org's weekly digest, then records the
// attempt in the ledger. A failed attempt stores a sanitized detail and starts no
// cooldown, exactly like an alert failure.
func SendDigest(ctx context.Context, st *store.Store, s store.DigestSettings, now time.Time) error {
	d, err := st.BuildWeeklyDigest(s.OrgID, now)
	if err != nil {
		return err
	}
	baseURL, _ := st.Setting(store.SettingAlertsBaseURL)
	subject, plain, htmlBody := RenderDigest(d, baseURL)

	row, err := st.AlertChannel(s.OrgID, s.ChannelID)
	if err != nil {
		return fmt.Errorf("digest channel %d: %w", s.ChannelID, err)
	}
	ch, err := ChannelFromStore(*row)
	if err != nil {
		return err
	}
	if ch.Type != "email" {
		return fmt.Errorf("digest channel %q is not an email channel", row.Name)
	}
	var to []string
	for _, part := range strings.Split(s.Recipients, ",") {
		if addr := strings.TrimSpace(part); addr != "" {
			to = append(to, addr)
		}
	}

	sendErr := (&Email{Cfg: ch}).SendMultipart(subject, plain, htmlBody, to)
	delivery := store.AlertDelivery{
		OrgID: s.OrgID, Channel: ch.ID, ChannelName: row.Name,
		Rule: "weekly_digest", RuleName: "Weekly health digest",
		TargetKey: store.ISOWeekKey(now), SentAt: now,
	}
	if sendErr != nil {
		delivery.Status = store.AlertStatusFailed
		delivery.Detail = SanitizeError(sendErr)
		if err := st.RecordAlertDelivery(delivery); err != nil {
			log.Printf("digest: record failure: %v", err)
		}
		return fmt.Errorf("%s", delivery.Detail)
	}
	delivery.Status = store.AlertStatusSent
	if err := st.RecordAlertDelivery(delivery); err != nil {
		log.Printf("digest: record send: %v", err)
	}
	return nil
}

// maybeSendDigests is the scheduler: for every enabled org whose slot has passed
// in the current ISO week, claim the week and send once. The claim is the
// idempotency — a second tick, a restart, or a crash mid-send cannot produce a
// duplicate, because the row exists and only a failed or stale attempt is
// re-claimable.
//
// Single-process assumption: one monitor owns the database. A second instance
// against the same file would race the lease at most once per week, and the
// documented deployment is one process.
func (d *Dispatcher) maybeSendDigests(now time.Time) {
	settings, err := d.st.EnabledOrgDigestSettings()
	if err != nil {
		log.Printf("digest: list settings: %v", err)
		return
	}
	week := store.ISOWeekKey(now)
	for _, s := range settings {
		if !digestDue(s, now) {
			continue
		}
		ok, err := d.st.ClaimDigestRun(s.OrgID, week, now, 3, 5*time.Minute)
		if err != nil {
			log.Printf("digest: claim org %d: %v", s.OrgID, err)
			continue
		}
		if !ok {
			continue
		}
		status, detail := store.DigestSent, ""
		if serr := SendDigest(context.Background(), d.st, s, now); serr != nil {
			status, detail = store.DigestFailed, SanitizeError(serr)
			log.Printf("digest: org %d week %s failed (retried on a later tick): %s", s.OrgID, week, detail)
		}
		if err := d.st.FinishDigestRun(s.OrgID, week, status, detail, now); err != nil {
			log.Printf("digest: finish org %d: %v", s.OrgID, err)
		}
	}
}

// digestDue reports whether the current UTC time is at or past this org's slot in
// the current ISO week.
func digestDue(s store.DigestSettings, now time.Time) bool {
	utc := now.UTC()
	sunday := utc.AddDate(0, 0, -int(utc.Weekday()))
	slot := time.Date(sunday.Year(), sunday.Month(), sunday.Day()+s.Weekday, s.HourUTC, 0, 0, 0, time.UTC)
	return !utc.Before(slot)
}
