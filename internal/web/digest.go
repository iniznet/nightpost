package web

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/alerts"
	"github.com/iniznet/nightpost/internal/store"
)

// Configure is not the only door: a client reaches the printable digest from Now.
// A viewer may read it — it is a report about their own org, and it is the proof
// of value the plan asks for. Only an owner or an admin may change the schedule
// or send one now.

func (s *server) handleDigest(w http.ResponseWriter, r *http.Request) {
	s.renderDigest(w, r, nil)
}

func (s *server) renderDigest(w http.ResponseWriter, r *http.Request, extra map[string]any) {
	org, t, ok := s.pageOrg(w, r)
	if !ok {
		return
	}
	now := time.Now()
	dg, err := s.st.BuildWeeklyDigest(org.ID, now)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	settings, err := s.st.OrgDigestSettings(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	runs, err := s.st.DigestRuns(org.ID, 12)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	channels, err := s.st.ListAlertChannels(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var emailChannels []store.AlertChannel
	for _, c := range channels {
		if c.Type == "email" {
			emailChannels = append(emailChannels, c)
		}
	}

	data := s.baseData(r, t, PageDigest)
	data["Org"] = org
	data["Digest"] = dg
	data["Settings"] = settings
	data["Runs"] = runs
	data["EmailChannels"] = emailChannels
	data["CanManage"] = accessScope(r).canWriteOrg(org.ID)
	data["WeekdayNames"] = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	data["Weekdays"] = []int{0, 1, 2, 3, 4, 5, 6}
	data["Hours"] = hourOptions()
	data["CurrentWeek"] = store.ISOWeekKey(now)
	for k, v := range extra {
		data[k] = v
	}
	if err := s.digest.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("render digest: %v", err)
	}
}

func hourOptions() []int {
	out := make([]int, 0, 24)
	for h := 0; h < 24; h++ {
		out = append(out, h)
	}
	return out
}

// digestOrgFromForm resolves the org a mutation names, scoped to the caller.
func (s *server) digestOrgFromForm(w http.ResponseWriter, r *http.Request) (store.Org, bool) {
	sc := accessScope(r)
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

func (s *server) handleDigestSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin digest settings rejected", http.StatusForbidden)
		return
	}
	org, ok := s.digestOrgFromForm(w, r)
	if !ok {
		return
	}
	if !s.requireOrgWrite(w, r, org.ID) {
		return
	}
	channelID, _ := strconv.ParseInt(strings.TrimSpace(r.FormValue("channel_id")), 10, 64)
	weekday, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("weekday")))
	hour, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("hour_utc")))
	settings := store.DigestSettings{
		OrgID: org.ID, Enabled: r.FormValue("enabled") != "",
		ChannelID: channelID, Recipients: r.FormValue("recipients"),
		Weekday: weekday, HourUTC: hour,
	}
	if err := s.st.SaveOrgDigestSettings(settings); err != nil {
		s.renderDigest(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "digest.settings.save", org.Slug,
		"enabled="+strconv.FormatBool(settings.Enabled)+" weekday="+strconv.Itoa(weekday)+" hour="+strconv.Itoa(hour))
	w.Header().Set("Cache-Control", "no-store")
	s.renderDigest(w, r, map[string]any{"Flash": "Digest schedule saved"})
}

// handleDigestSend is the ad-hoc send. It writes a ledger row under\n// weekly_digest but never touches the week's run row, so pressing it cannot block
// the scheduled send.
func (s *server) handleDigestSend(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin digest send rejected", http.StatusForbidden)
		return
	}
	org, ok := s.digestOrgFromForm(w, r)
	if !ok {
		return
	}
	if !s.requireOrgWrite(w, r, org.ID) {
		return
	}
	settings, err := s.st.OrgDigestSettings(org.ID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if settings.ChannelID == 0 {
		s.renderDigest(w, r, map[string]any{"Error": "Choose an email channel first, then send."})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := alerts.SendDigest(ctx, s.st, settings, time.Now()); err != nil {
		_ = s.st.RecordAdminAction(s.actor(r), "digest.send", org.Slug, "failed: "+alerts.SanitizeError(err))
		s.renderDigest(w, r, map[string]any{"Error": "Digest send failed: " + alerts.SanitizeError(err)})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "digest.send", org.Slug, "sent")
	w.Header().Set("Cache-Control", "no-store")
	s.renderDigest(w, r, map[string]any{"Flash": "Digest sent to " + org.Name})
}
