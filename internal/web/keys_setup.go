package web

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/ingest"
	"github.com/iniznet/nightpost/internal/store"
)

// S5: onboarding verification. One page answers "is this project actually
// talking to me, and if not, why" from the in-memory registry, so Recheck is a
// plain reload and no producer has to be trusted.

// projectSlug bounds a project key to a shape a URL and an env var can carry.
var projectSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// SignalRow is one line of the six-signal checklist.
type SignalRow struct {
	Label string
	At    time.Time
}

// ProjectDiagnostic is one row of the diagnostics tables and the whole setup
// verdict. Counters are live ("since restart"); last-seen survives a restart.
type ProjectDiagnostic struct {
	Key          string
	Status       string
	Detail       string
	Accepted     int64
	AuthRejected int64
	CORSRejected int64
	RateLimited  int64
	Rejected     int64
	Dropped      int64
	LastSeen     time.Time
	Signals      []SignalRow
}

// SetupSnippet is one copyable block.
type SetupSnippet struct {
	Title string
	Note  string
	Code  string
}

func unixTime(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}

func maxInt64(v ...int64) int64 {
	var out int64
	for _, n := range v {
		if n > out {
			out = n
		}
	}
	return out
}

// diagnose turns counters into the one verdict an operator acts on. The most
// recent refusal wins, because it is the one still happening.
func diagnose(s ingest.Snapshot, now time.Time) (string, string) {
	lastAccepted := maxInt64(s.LastErrorAt, s.LastProfileAt, s.LastQueryAt, s.LastJobAt, s.LastReleaseAt, s.LastLogAt)
	lastRefusal := maxInt64(s.LastAuthRejectAt, s.LastCORSRejectAt, s.LastRateLimitAt, s.LastRejectedAt)

	// The MOST RECENT refusal decides, not the first one in a fixed order: an
	// old auth failure must not mask a CORS block that started a minute ago.
	if lastRefusal > 0 && lastRefusal >= lastAccepted {
		switch lastRefusal {
		case s.LastAuthRejectAt:
			return "Auth failing", "A recent request was refused for a missing or wrong key. Send the project key as X-Monitor-Key (or Authorization: Bearer). The presented value is never logged."
		case s.LastCORSRejectAt:
			return "CORS blocked", "A browser request came from an origin this project does not allowlist. Set the project's Browser origin on the keys page; never use a wildcard on an ingest route."
		case s.LastRateLimitAt:
			return "Throttled", "The project exceeded the ingest budget (or the auto-provision limit). Raise the ceiling at Settings, or batch the producer."
		case s.LastRejectedAt:
			return "Rejected payload", "Requests reach the ingest route but the handler refuses the body. Check the content type, the JSON shape and the body size."
		}
	}

	switch {
	case lastAccepted > 0:
		return "Connected", "At least one signal has been stored. The checklist below shows which kinds arrived."
	default:
		return "Waiting for first event", "Nothing has arrived yet. Run the curl smoke test below from the machine that runs the producer."
	}
}

func diagnoseSnapshot(s ingest.Snapshot, now time.Time) ProjectDiagnostic {
	status, detail := diagnose(s, now)
	return ProjectDiagnostic{
		Key:          s.ProjectKey,
		Status:       status,
		Detail:       detail,
		Accepted:     s.Accepted,
		AuthRejected: s.AuthRejected,
		CORSRejected: s.CORSRejected,
		RateLimited:  s.RateLimited,
		Rejected:     s.RejectedPayload,
		Dropped:      s.Dropped,
		LastSeen:     unixTime(maxInt64(s.LastErrorAt, s.LastProfileAt, s.LastQueryAt, s.LastJobAt, s.LastReleaseAt, s.LastLogAt)),
		Signals: []SignalRow{
			{"Errors", unixTime(s.LastErrorAt)},
			{"Traces/Profiles", unixTime(s.LastProfileAt)},
			{"Queries", unixTime(s.LastQueryAt)},
			{"Jobs", unixTime(s.LastJobAt)},
			{"Releases", unixTime(s.LastReleaseAt)},
			{"Logs", unixTime(s.LastLogAt)},
		},
	}
}

// liveDiagnostics returns the registry snapshot keyed by project.
func liveDiagnostics() map[string]ingest.Snapshot {
	out := map[string]ingest.Snapshot{}
	for _, s := range ingest.Metrics.Snapshot() {
		out[s.ProjectKey] = s
	}
	return out
}

// diagnosticsFor renders exactly the given keys, in order. A project with no
// traffic still gets a row (status "Waiting for first event").
func diagnosticsFor(keys []string) []ProjectDiagnostic {
	live := liveDiagnostics()
	now := time.Now()
	out := make([]ProjectDiagnostic, 0, len(keys))
	for _, key := range keys {
		s, ok := live[key]
		if !ok {
			s = ingest.Snapshot{ProjectKey: key}
		}
		out = append(out, diagnoseSnapshot(s, now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// baseURL is where a producer should send. An operator-set alerts base URL
// wins; otherwise the request host is the honest answer.
func (s *server) baseURL(r *http.Request) string {
	if v, err := s.st.Setting(store.SettingAlertsBaseURL); err == nil && strings.TrimSpace(v) != "" {
		return strings.TrimRight(strings.TrimSpace(v), "/")
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// setupSnippets are the copyable starting points. The key is a placeholder on
// purpose: a static page must never render a stored secret.
func setupSnippets(base, project string) []SetupSnippet {
	smoke := fmt.Sprintf(`curl -sS -X POST %s/ingest/%s/error \
  -H 'X-Monitor-Key: <INGEST_KEY>' \
  -H 'Content-Type: application/json' \
  -d '{"message":"hello from setup"}'`, base, project)

	laravel := fmt.Sprintf(`composer require nightpost/laravel

NIGHTPOST_URL=%s
NIGHTPOST_PROJECT=%s
NIGHTPOST_KEY=<INGEST_KEY>`, base, project)

	js := fmt.Sprintf(`npm i @nightpost/js

NIGHTPOST_URL=%s
NIGHTPOST_PROJECT=%s`, base, project)

	otlp := fmt.Sprintf(`OTEL_EXPORTER_OTLP_ENDPOINT=%s
OTEL_EXPORTER_OTLP_HEADERS=x-monitor-key=<INGEST_KEY>

# traces -> %s/v1/traces?project=%s
# logs   -> %s/v1/logs?project=%s`, base, base, project, base, project)

	return []SetupSnippet{
		{
			Title: "Smoke test (any producer)",
			Note:  "A 200 that stores one error proves the URL, the key and the project name in one call.",
			Code:  smoke,
		},
		{
			Title: "Laravel",
			Note:  "Install nightpost/laravel, then point it at this install. Env names follow that package's README.",
			Code:  laravel,
		},
		{
			Title: "Browser JS / SvelteKit",
			Note:  "Browser reporters need this project's Browser origin allowlist set on the keys page. Never set a wildcard: these routes accept unauthenticated browser posts.",
			Code:  js,
		},
		{
			Title: "OpenTelemetry (OTLP)",
			Note:  "The collector carries the project as a query value on the standard OTLP paths.",
			Code:  otlp,
		},
		{
			Title: "Sentry SDK compatibility",
			Note:  "Point an existing Sentry SDK at this install; the DSN carries the project.",
			Code:  fmt.Sprintf("SENTRY_DSN=%s/api/%s/store", base, project),
		},
	}
}

// handleKeySetup is the per-project verification page.
func (s *server) handleKeySetup(w http.ResponseWriter, r *http.Request) {
	if !accessScope(r).canWriteAny() {
		s.failStatus(w, r, http.StatusForbidden, "your role cannot manage ingest keys")
		return
	}
	t, ok := s.scopedToolbar(w, r)
	if !ok {
		return
	}
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	if project == "" || !accessScope(r).canSeeProject(project) {
		http.NotFound(w, r)
		return
	}

	live, ok := liveDiagnostics()[project]
	if !ok {
		live = ingest.Snapshot{ProjectKey: project}
	}
	diag := diagnoseSnapshot(live, time.Now())

	data := s.baseData(r, t, PageKeys)
	data["Project"] = project
	data["Diagnostic"] = diag
	data["Snippets"] = setupSnippets(s.baseURL(r), project)
	data["HasKey"] = false
	if projects, err := s.st.ListProjects(); err == nil {
		for _, p := range projects {
			if p.Key == project {
				data["HasKey"] = p.HasKey
			}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := s.keysSetup.ExecuteTemplate(w, "layout", data); err != nil {
		log.Printf("render key setup: %v", err)
	}
}

// handleKeyCreate registers one project inside the caller's active org, mints
// its key, and makes it admissible before the response is written.
func (s *server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	if !accessScope(r).canWriteAny() {
		s.failStatus(w, r, http.StatusForbidden, "your role cannot manage ingest keys")
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin create rejected", http.StatusForbidden)
		return
	}
	// A configure page: an org with zero projects creates its FIRST project
	// here, so this one call site opts into the empty-org path (#44).
	t, ok := s.scopedConfigure(w, r)
	if !ok {
		return
	}
	project := strings.ToLower(strings.TrimSpace(r.FormValue("project")))
	if !projectSlug.MatchString(project) {
		s.renderKeys(w, r, map[string]any{"CreateError": "Use lowercase letters, digits, dot, dash or underscore (max 64 characters), starting with a letter or digit."})
		return
	}
	org, err := s.st.OrgBySlug(t.Org)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.st.CreateProjectInOrg(project, org.ID); err != nil {
		if errors.Is(err, store.ErrProjectExists) {
			s.renderKeys(w, r, map[string]any{"CreateError": fmt.Sprintf("Project %q already exists.", project)})
			return
		}
		s.fail(w, r, err)
		return
	}

	secret, err := s.st.RotateIngestKey(project)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// Admission must never wait for the KeyGate cache TTL: the operator is
	// about to paste this key into a producer.
	if s.gate != nil {
		s.gate.Invalidate(project)
	}
	ingest.Metrics.RegisterProject(project)

	actor := "operator"
	if sc := accessScope(r); sc != nil && sc.Email != "" {
		actor = sc.Email
	}
	if err := s.st.RecordAdminAction(actor, "project.create", project, "org="+org.Slug); err != nil {
		log.Printf("audit project.create %q: %v", project, err)
	}
	log.Printf("project created: %q in org %q", project, org.Slug)

	w.Header().Set("Cache-Control", "no-store")
	s.renderKeys(w, r, map[string]any{
		"NewKey": secret, "NewKeyProject": project, "SetupProject": project,
	})
}

// setupURL is one helper so the templates never hand-build the query.
func setupURL(project string) string {
	return "/keys/setup?project=" + url.QueryEscape(project)
}
