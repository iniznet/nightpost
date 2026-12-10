package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/iniznet/nightpost/internal/alerts"
	"github.com/iniznet/nightpost/internal/ingest"
	"github.com/iniznet/nightpost/internal/store"
	"github.com/iniznet/nightpost/internal/web"
)

func main() {
	dbPath := flag.String("db", "monitor.db", "sqlite database path")
	httpAddr := flag.String("http", ":8000", "HTTP listen address (UI + Sentry ingest)")
	sockAddr := flag.String("socket", ":9913", "Monolog TCP socket listen address")
	retentionDays := flag.Int("retention-days", 30, "delete occurrences older than this many days (issues are kept)")
	pruneInterval := flag.Duration("prune-interval", 10*time.Minute, "how often the retention cycle runs")
	corsOrigin := flag.String("cors-origin", "", "browser origin allowed to POST first-party error/profile reports (empty = no CORS)")
	occurrenceCap := flag.Int("occurrence-cap", 30, "max occurrence rows stored per issue fingerprint per minute (0 = unlimited)")
	ingestRate := flag.Float64("ingest-rate", 50, "ingest events per second allowed per project before 429")
	ingestBurst := flag.Float64("ingest-burst", 100, "ingest burst ceiling per project")
	ingressGlobalRate := flag.Float64("ingress-global-rate", 500, "coarse ingest ceiling across ALL projects, events/s")
	ingressGlobalBurst := flag.Float64("ingress-global-burst", 1000, "coarse ingest burst across all projects")
	ingressIPRate := flag.Float64("ingress-ip-rate", 100, "coarse ingest ceiling per source address, events/s (0 disables — the right setting behind a reverse proxy, where every request shares the proxy address)")
	ingressIPBurst := flag.Float64("ingress-ip-burst", 200, "coarse per-source-address burst")
	requireRegistered := flag.Bool("require-registered", true, "refuse an ingest POST that names a project nobody registered (401) instead of auto-provisioning it; default ON in this product build - pass -require-registered=false to restore the legacy auto-provision posture")
	maxAutoProjects := flag.Int("max-auto-projects", 500, "max projects auto-provisioned from unsigned ingest before a NEW name is refused (0 = unbounded)")
	requireIngestKeys := flag.Bool("require-ingest-keys", false, "refuse unsigned ingest entirely — set this once ingest is reachable through a public ingress")
	sessionSecret := flag.String("session-secret", "", "HMAC key for dashboard session cookies (empty = random per boot; sessions die on restart)")
	cookieSecure := flag.Bool("cookie-secure", false, "mark the session cookie Secure; set this when TLS terminates at a reverse proxy, because the connection to this server is then plain HTTP and cannot be auto-detected")
	sessionSecretFile := flag.String("session-secret-file", "", "file holding the session key (0600); loaded when -session-secret is empty, and a generated key is PERSISTED there so sessions survive restarts")
	resetAdmin := flag.String("reset-admin", "", "one-shot: reset (or create) this admin email's password, write it to a 0600 file, and exit — never printed to the log")
	resetAdminOut := flag.String("reset-admin-out", "", "where -reset-admin writes the minted password (default <db-dir>/admin-reset.txt, mode 0600)")
	alertsConfig := flag.String("alerts-config", "", "path to alerts JSON (channels + rules); empty = alerting disabled")
	fresh := flag.Bool("fresh", false, "delete the SQLite database files (including -wal/-shm) before opening, forcing a clean v2 schema rebuild (v1 data is dropped)")
	flag.Parse()

	if *fresh {
		removeDBFiles(*dbPath)
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer st.Close()
	st.MaxOccPerMin.Store(int64(*occurrenceCap))
	// the process flags are IMPORT-ONCE defaults. SeedSettings only
	// writes ABSENT keys, so a value an operator changed at /settings survives
	// every restart and redeploy.
	if err := st.SeedSettings(store.SettingDefaults{
		RetentionDays:        *retentionDays,
		PruneIntervalMinutes: pruneMinutes(*pruneInterval),
		OccurrenceCap:        *occurrenceCap,
		ProfilesPerProject:   5000,
		IngestRate:           *ingestRate,
		IngestBurst:          *ingestBurst,
	}); err != nil {
		log.Fatalf("seed settings: %v", err)
	}
	st.MaxOccPerMin.Store(int64(st.SettingInt(store.SettingOccurrenceCap, *occurrenceCap)))
	logDBGuard(*dbPath)
	if n, uerr := st.UnsignedProjectCount(); uerr == nil && n > 0 {
		log.Printf("WARNING: %d project(s) accept unsigned ingest (no key) — rotate keys at /keys; the unsigned path is deprecated (#157)", n)
	}

	mon := &ingest.Monolog{Store: st}
	// the budget is LIVE: seeded from the settings table (the flag is the
	// import-once fallback) and refreshed by budgetLoop, so /settings and the
	// operator API can change a plan's ingest ceiling without a restart.
	sh := ingest.NewShaper(
		st.SettingFloat(store.SettingIngestRate, *ingestRate),
		st.SettingFloat(store.SettingIngestBurst, *ingestBurst),
		ingest.WithSettings(st),
	)
	gate := ingest.NewKeyGate(st, 5*time.Second)
	gate.ConfigureAutoProvision(*maxAutoProjects, *requireIngestKeys)
	gate.RequireRegistered(*requireRegistered)
	guard := ingest.NewIngressGuard(*ingressGlobalRate, *ingressGlobalBurst, *ingressIPRate, *ingressIPBurst)
	cors := ingest.NewCORSResolver(*corsOrigin, st.ProjectCORSOrigin, 30*time.Second)
	if *resetAdmin != "" {
		email := strings.ToLower(strings.TrimSpace(*resetAdmin))
		pw, rerr := st.ResetAdminPassword(email)
		if rerr != nil {
			log.Fatalf("reset-admin: %v", rerr)
		}
		out := *resetAdminOut
		if out == "" {
			out = filepath.Join(filepath.Dir(*dbPath), "admin-reset.txt")
		}
		if werr := os.WriteFile(out, []byte(pw+"\n"), 0o600); werr != nil {
			log.Fatalf("reset-admin: write %s: %v", out, werr)
		}
		_ = os.Chmod(out, 0o600)
		// The password is deliberately NOT logged: the container's stdout lands
		// in the json-file log and would keep the credential for the log's
		// whole rotation window.
		log.Printf("admin %q password reset — written to %s (mode 0600). Read it there and delete the file; it is not printed anywhere. Restart without -reset-admin when done.", email, out)
		return
	}
	secret, serr := resolveSessionSecret(*sessionSecret, *sessionSecretFile)
	if serr != nil {
		log.Fatalf("session secret: %v", serr)
	}
	// -alerts-config is a ONE-TIME seed, not the live configuration. It is read
	// only while the DB holds no alert rows and the seed sentinel is unset; after
	// that the database wins, so editing the file changes nothing.
	if *alertsConfig != "" {
		acfg, aerr := alerts.LoadConfig(*alertsConfig)
		if aerr != nil {
			log.Fatalf("alerts config: %v", aerr)
		}
		seeded, serr := alerts.SeedFromConfig(st, acfg)
		if serr != nil {
			log.Fatalf("alerts seed: %v", serr)
		}
		if seeded {
			log.Printf("alerts: seeded %d channel(s) and %d rule(s) from %s into org %d — the database is authoritative from now on",
				len(acfg.Channels), len(acfg.Rules), *alertsConfig, store.DefaultOrgID)
		} else {
			log.Printf("alerts: %s ignored; the database already holds the alert configuration", *alertsConfig)
		}
	}
	// The dispatcher always runs: with no channels configured it has nothing to
	// send, and the first channel added in the UI works without a restart.
	{
		tick := time.Duration(st.SettingInt(store.SettingAlertsTickSeconds, 60)) * time.Second
		baseURL, _ := st.Setting(store.SettingAlertsBaseURL)
		disp := alerts.NewDBDispatcher(st, baseURL, tick)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go disp.Run(ctx)
		log.Printf("alerts: dispatcher armed (db-backed, tick %s)", tick)
	}
	auth := web.NewAuth(st, secret)
	auth.SetCookieSecure(*cookieSecure)
	go func() {
		if err := mon.ListenAndServe(*sockAddr); err != nil {
			log.Printf("monolog socket stopped: %v", err)
		}
	}()

	go retentionLoop(st, *retentionDays, *pruneInterval)
	go budgetLoop(st, sh, *ingestRate, *ingestBurst)
	go derivedLoop(st)

	// S5: hydrate the diagnostics registry from SQLite before serving, so a
	// restart keeps each project's last-seen instead of resetting it.
	if projects, err := st.ListProjects(); err == nil {
		keys := make([]string, 0, len(projects))
		for _, p := range projects {
			keys = append(keys, p.Key)
		}
		seeded := map[string]ingest.Telemetry{}
		if states, serr := st.LoadProjectTelemetryStates(); serr == nil {
			for key, t := range states {
				seeded[key] = ingest.Telemetry{
					ProjectKey: key, LastErrorAt: t.LastErrorAt, LastProfileAt: t.LastProfileAt,
					LastQueryAt: t.LastQueryAt, LastJobAt: t.LastJobAt,
					LastReleaseAt: t.LastReleaseAt, LastLogAt: t.LastLogAt,
				}
			}
		}
		ingest.Metrics.Hydrate(keys, seeded)
	}

	telemetryCtx, stopTelemetry := context.WithCancel(context.Background())
	defer stopTelemetry()
	go telemetryLoop(telemetryCtx, st)

	mux := http.NewServeMux()
	// route order: coarse guard → key gate → per-project shaper →
	// handler. The guard is OUTERMOST because a {project}-name flood must be
	// throttled before any key lookup or DB work, and its ceiling is keyed on
	// nothing the caller picks. The shaper is INNERMOST because its bucket is
	// keyed on that chosen name — it can only ever be a per-tenant fairness
	// limit, never the DoS ceiling.
	chain := func(project func(*http.Request) string, next http.HandlerFunc) http.HandlerFunc {
		return ingest.WithIngressGuard(guard, ingest.WithKeyGate(gate, project, ingest.WithShaper(sh, ingest.Observe(project, next))))
	}
	mux.HandleFunc("POST /ingest/{project}/sentry", chain(ingest.PathProject, ingest.SentryHandler(st)))
	mux.HandleFunc("POST /ingest/{project}/profile", ingest.WithCORSSource(cors.OriginFor, chain(ingest.PathProject, ingest.ProfileHandler(st))))
	mux.HandleFunc("POST /ingest/{project}/error", ingest.WithCORSSource(cors.OriginFor, chain(ingest.PathProject, ingest.ErrorHandler(st))))
	mux.HandleFunc("POST /ingest/{project}/xhprof", chain(ingest.XHProfProject, ingest.XHProfHandler(st)))
	mux.HandleFunc("POST /ingest/{project}/query", chain(ingest.PathProject, ingest.QueryHandler(st)))
	mux.HandleFunc("POST /ingest/{project}/job", chain(ingest.PathProject, ingest.JobHandler(st)))
	mux.HandleFunc("POST /ingest/{project}/release", chain(ingest.PathProject, ingest.ReleaseHandler(st)))
	mux.HandleFunc("POST /ingest/{project}/session", chain(ingest.PathProject, ingest.SessionHandler(st)))
	// R2-4: source maps are a write, so they ride the same chain as every other
	// ingest route: ingress ceiling, key gate, then the per-project shaper.
	mux.HandleFunc("POST /ingest/{project}/sourcemaps", chain(ingest.PathProject, ingest.SourcemapHandler(st)))
	// OpenTelemetry collectors, JSON only. The collector is configured with ONE
	// endpoint, so the project travels as ?project= instead of a path segment and
	// falls back to the install's first project.
	mux.HandleFunc("POST /v1/traces", chain(ingest.OTLPProject(st), ingest.TracesHandler(st)))
	mux.HandleFunc("POST /v1/logs", chain(ingest.OTLPProject(st), ingest.LogsHandler(st)))
	// Sentry SDK compatibility: sentry-laravel POSTs envelopes to /api/{id}/store.
	mux.HandleFunc("POST /api/{project}/store", chain(ingest.PathProject, ingest.SentryHandler(st)))
	mux.HandleFunc("POST /api/{project}/store/", chain(ingest.PathProject, ingest.SentryHandler(st)))
	mux.HandleFunc("POST /api/{project}/envelope", chain(ingest.PathProject, ingest.SentryHandler(st)))
	// spiral-packages/profiler compatibility: PROFILER_ENDPOINT posts here
	// (project key = HTTP Basic username, e.g. http://backend@monitor:8000/...).
	mux.HandleFunc("POST /api/profiler/store", chain(ingest.XHProfProject, ingest.XHProfHandler(st)))
	mux.HandleFunc("POST /api/{project}/profiler/store", chain(ingest.XHProfProject, ingest.XHProfHandler(st)))
	// Browser preflight for the first-party reporter endpoints.
	mux.HandleFunc("OPTIONS /ingest/{project}/error", ingest.PreflightSource(cors.OriginFor))
	// The session beacon is posted from the reader page, so its preflight is
	// the same allowlist check the other browser emitters use.
	mux.HandleFunc("OPTIONS /ingest/{project}/session", ingest.PreflightSource(cors.OriginFor))
	mux.HandleFunc("OPTIONS /ingest/{project}/profile", ingest.PreflightSource(cors.OriginFor))
	// Health contract. /up is LIVENESS — the process answers, and it
	// deliberately never touches the database, so a sick store cannot get the
	// container killed and restarted into the same sickness. /ready is
	// READINESS: the store must answer a real query. Both are unauthenticated,
	// so both stay minimal — status, db and the build revision, never a tenant
	// count or anything else an unauthenticated caller should not learn.
	mux.HandleFunc("GET /up", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	// exposes the ingest-rejection counters on the machine-readable
	// health leg as well as the footer strip. They ride /ready, not /up: /up
	// must stay trivial, because a liveness probe that does work can get
	// a container restarted into the same condition.
	health := web.IngestHealth{
		ShaperRejections:  sh.Rejections,
		KeyGateRejections: gate.Rejections,
		UnknownAdmits:     gate.UnknownAdmits,
		GateRefusals:      gate.Refusals,
		GuardGlobal:       guard.GlobalRejections,
		GuardIP:           guard.IPRejections,
	}
	mux.HandleFunc("GET /ready", readyHandler(st, health))
	web.Register(mux, st, gate, auth, web.WithIngestHealth(health), web.WithCORSInvalidator(cors), web.WithSettingDefaults(store.SettingDefaults{
		RetentionDays:        *retentionDays,
		PruneIntervalMinutes: pruneMinutes(*pruneInterval),
		OccurrenceCap:        *occurrenceCap,
		ProfilesPerProject:   5000,
		IngestRate:           *ingestRate,
		IngestBurst:          *ingestBurst,
	}))

	srv := &http.Server{Addr: *httpAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-stop
		stopTelemetry()
		flushTelemetry(st)
		_ = mon.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()

	log.Printf("nightpost listening on %s (socket %s)", *httpAddr, *sockAddr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("http server: %v", err)
	}
}

type mountPoint struct{ dir, fstype string }

// logDBGuard prints the resolved DB path and the filesystem mount holding
// it, warning loudly when the database would live in the container layer
// and be wiped by the next deploy .
// resolveSessionSecret returns the dashboard cookie key.
//
// Precedence: the -session-secret flag, then the file named by
// -session-secret-file, then a fresh random key. With a file configured a
// GENERATED key is persisted (0600) instead of being thrown away at exit: the
// old random-per-boot default silently logged every admin out on each deploy,
// which is precisely what a one-command install must not do.
func resolveSessionSecret(flagValue, filePath string) ([]byte, error) {
	if flagValue != "" {
		return []byte(flagValue), nil
	}
	if filePath == "" {
		log.Printf("WARNING: -session-secret/-session-secret-file unset; generated a per-boot key — dashboard sessions will not survive restarts")
		return randomSessionSecret()
	}
	if b, err := os.ReadFile(filePath); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			log.Printf("session secret loaded from %s", filePath)
			return []byte(s), nil
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", filePath, err)
	}

	secret, err := randomSessionSecret()
	if err != nil {
		return nil, err
	}
	if dir := filepath.Dir(filePath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", dir, err)
		}
	}
	// The secret is already the hex form that is written, so the file and the
	// in-process key are byte-identical.
	if err := os.WriteFile(filePath, []byte(string(secret)+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("persist session secret to %s: %w", filePath, err)
	}
	_ = os.Chmod(filePath, 0o600)
	log.Printf("session secret generated and persisted to %s (mode 0600) — dashboard sessions now survive restarts", filePath)
	return secret, nil
}

// randomSessionSecret returns the key in the SAME hex form the file holds.
// Returning raw bytes here would make the persisted file a different key from
// the one this boot used — i.e. sessions would still die on restart, which is
// the whole defect this is meant to fix.
func randomSessionSecret() ([]byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, fmt.Errorf("session secret entropy: %w", err)
	}
	return []byte(hex.EncodeToString(raw)), nil
}

// readyHandler is the readiness leg of the health contract: 200 when the
// store answers a real query, 503 carrying the error when it does not. It is a
// function rather than an inline closure so both branches are testable.
func readyHandler(st *store.Store, h web.IngestHealth) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Aggregate counters only — still no tenant figure, because this leg is
		// unauthenticated. A nil accessor (the zero IngestHealth) is skipped
		// rather than dereferenced, so the handler is safe to construct bare.
		ingestCounters := map[string]any{}
		addCounter := func(name string, f func() int64) {
			if f != nil {
				ingestCounters[name] = f()
			}
		}
		addCounter("shaper_rejections", h.ShaperRejections)
		addCounter("keygate_rejections", h.KeyGateRejections)
		addCounter("gate_refusals", h.GateRefusals)
		addCounter("unknown_admits", h.UnknownAdmits)
		addCounter("guard_global_rejections", h.GuardGlobal)
		addCounter("guard_ip_rejections", h.GuardIP)

		payload := map[string]any{"status": "ok", "db": "ok", "revision": buildRevision(), "ingest": ingestCounters}
		if err := st.Ping(); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			payload["status"] = "unavailable"
			// The error text is safe here: it names the store, never a tenant.
			payload["db"] = err.Error()
		}
		_ = json.NewEncoder(w).Encode(payload)
	}
}

// buildRevision reports the binary's VCS revision for the readiness payload,
// so "which build is actually deployed?" is answerable from the endpoint
// rather than by guessing at image tags.
func buildRevision() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				if len(s.Value) > 12 {
					return s.Value[:12]
				}
				if s.Value == "" {
					return "dev"
				}
				return s.Value
			}
		}
	}
	return "dev"
}

func logDBGuard(dbPath string) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		log.Printf("db path: %s (unresolved: %v)", dbPath, err)
		return
	}
	log.Printf("db path: %s", abs)
	m := dbMount(abs)
	if m == nil {
		return
	}
	if m.dir == "/" && m.fstype == "overlay" {
		log.Printf("WARNING: db %s sits on the container layer (%s) — data will not survive container replacement", abs, m.fstype)
		return
	}
	log.Printf("db mount: %s (%s) — persistent", m.dir, m.fstype)
}

// removeDBFiles deletes the database and its WAL/SHM sidecars before a
// --fresh boot, so the v2 schema is created from scratch rather than by
// additive migration over an older volume. Sidecars are removed first because
// deleting the main file while a WAL still exists can resurrect stale pages.
func removeDBFiles(dbPath string) {
	for _, p := range []string{dbPath + "-wal", dbPath + "-shm", dbPath} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Fatalf("fresh: remove %s: %v", p, err)
		}
	}
	log.Printf("fresh: removed %s", dbPath)
}

// dbMount finds the deepest /proc/mounts entry containing the path's
// directory; nil when it cannot be determined (non-Linux, unreadable file),
// which callers treat as unknown rather than unsafe.
func dbMount(path string) *mountPoint {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return nil
	}
	dir := filepath.Dir(path)
	var best *mountPoint
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		if strings.HasPrefix(dir, fields[1]) && (best == nil || len(fields[1]) > len(best.dir)) {
			best = &mountPoint{dir: fields[1], fstype: fields[2]}
		}
	}
	return best
}

// pruneMinutes renders a prune interval as whole minutes, never below 1.
func pruneMinutes(d time.Duration) int {
	m := int((d + time.Minute - 1) / time.Minute)
	if m < 1 {
		m = 1
	}
	return m
}

const (
	// journeysEvery is the cadence of the derived layer: journeys are materialised
	// from spans, and missed scheduled runs are stamped, on the same tick.
	journeysEvery = 5 * time.Minute
	// journeysTrailing is the span window one pass covers. It is deliberately
	// WIDER than the tick: a pass that fails, or a tick that slips, then leaves no
	// hole in the materialised data, because the next pass re-reads the overlap.
	journeysTrailing = 15 * time.Minute
)

// derivedLoop runs the derived layer once at boot and then on journeysEvery. It
// owns both halves because they read the same image of the last few minutes:
// journeys describe how a request travelled, the missed sweep describes the work
// that never started, and a reader comparing the two must not see one lag the
// other by a tick.
func derivedLoop(st *store.Store) {
	runOnce := func() {
		now := time.Now()
		if err := st.RecomputeJourneys(now.Add(-journeysTrailing), now); err != nil {
			log.Printf("journeys: recompute: %v", err)
		}
		missed, err := st.MarkMissedJobs(now)
		if err != nil {
			log.Printf("jobs: missed sweep: %v", err)
			return
		}
		if len(missed) > 0 {
			// The missed_run rule fires off these stamps on the next dispatcher
			// tick; the log line is what tells an operator the sweep ran at all.
			log.Printf("jobs: %d scheduled run(s) missed", len(missed))
		}
	}
	runOnce()
	t := time.NewTicker(journeysEvery)
	defer t.Stop()
	for range t.C {
		runOnce()
	}
}

// ingestBudgetRefresh bounds how long a saved ingest_rate/ingest_burst can sit
// unapplied. Ten seconds is short enough that an operator watching the page
// sees the change take effect, long enough that two primary-key reads cost
// nothing on the reader pool.
const ingestBudgetRefresh = 10 * time.Second

// applyBudget reads the two budget keys and applies them to the shaper. It
// returns the applied pair so the poller can log a change exactly once. Absent
// or unparseable rows fall back to the flags, which are the same import-once
// defaults the settings page renders.
func applyBudget(st *store.Store, sh *ingest.Shaper, fallbackRate, fallbackBurst float64) (float64, float64) {
	return sh.SetBudget(
		st.SettingFloat(store.SettingIngestRate, fallbackRate),
		st.SettingFloat(store.SettingIngestBurst, fallbackBurst),
	)
}

// budgetLoop keeps the per-project ingest budget in step with the settings
// table. Without it a saved value never reaches the limiter: the page stores
// it, and the shaper never reads it.
func budgetLoop(st *store.Store, sh *ingest.Shaper, fallbackRate, fallbackBurst float64) {
	rate, burst := applyBudget(st, sh, fallbackRate, fallbackBurst)
	for {
		time.Sleep(ingestBudgetRefresh)
		nextRate, nextBurst := applyBudget(st, sh, fallbackRate, fallbackBurst)
		if nextRate != rate || nextBurst != burst {
			log.Printf("ingest budget: %.3g events/s, burst %.3g (applied from settings, no restart)", nextRate, nextBurst)
			rate, burst = nextRate, nextBurst
		}
	}
}

// retentionLoop keeps the store bounded: occurrences age out, per-issue
// occurrence history is capped, and every project keeps its own rolling
// profile window. One cycle runs at boot, then on the interval; every cycle is
// chunked deletes on the single-writer connection.
//
// the loop RE-READS its knobs from the settings table each cycle, so an
// operator's change at /settings takes effect without a restart — the flags
// passed here are only the import-once fallback for an unseeded key.
func retentionLoop(st *store.Store, fallbackDays int, fallbackEvery time.Duration) {
	fallbackMinutes := pruneMinutes(fallbackEvery)
	runOnce := func() {
		days := st.SettingInt(store.SettingRetentionDays, fallbackDays)
		keep := st.SettingInt(store.SettingProfilesPerProject, 5000)
		st.MaxOccPerMin.Store(int64(st.SettingInt(store.SettingOccurrenceCap, int(st.MaxOccPerMin.Load()))))
		msg, err := st.RunRetention(days, keep)
		if err != nil {
			log.Printf("retention: %v", err)
			return
		}
		log.Print(msg)
		// A requested purge drains here, one bounded statement per cycle: the
		// request path never deletes rows (iniznet/nightpost#12).
		if project, done, err := st.DrainPurgeStep(); err != nil {
			log.Printf("purge: %v", err)
		} else if project != "" {
			log.Printf("purge %s: step drained (finished=%v)", project, done)
		}
	}
	runOnce()
	for {
		minutes := st.SettingInt(store.SettingPruneMinutes, fallbackMinutes)
		if minutes <= 0 {
			minutes = fallbackMinutes
		}
		time.Sleep(time.Duration(minutes) * time.Minute)
		runOnce()
	}
}

// telemetryLoop persists last-seen at a human pace. The counters stay in
// memory: a per-event write on the ingest path is the one thing this must not do.
func telemetryLoop(ctx context.Context, st *store.Store) {
	tick := time.NewTicker(60 * time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			flushTelemetry(st)
		}
	}
}

// flushTelemetry writes only the projects whose last-seen moved.
func flushTelemetry(st *store.Store) {
	dirty := ingest.Metrics.Dirty()
	if len(dirty) == 0 {
		return
	}
	batch := make([]store.ProjectTelemetryState, 0, len(dirty))
	for _, t := range dirty {
		batch = append(batch, store.ProjectTelemetryState{
			ProjectKey: t.ProjectKey, LastErrorAt: t.LastErrorAt, LastProfileAt: t.LastProfileAt,
			LastQueryAt: t.LastQueryAt, LastJobAt: t.LastJobAt,
			LastReleaseAt: t.LastReleaseAt, LastLogAt: t.LastLogAt,
		})
	}
	if err := st.UpsertProjectTelemetryStates(batch); err != nil {
		log.Printf("telemetry flush: %v", err)
	}
}
