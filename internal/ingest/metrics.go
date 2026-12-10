package ingest

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// S5: per-project ingest diagnostics.
//
// The registry is deliberately bounded. A named entry exists only for a project
// that is registered in SQLite; every other name — including 10,000 unique
// bogus slugs — lands in one fixed "_unknown" bucket. Memory is therefore a
// function of the install's projects, never of what a caller sends.

// Signal names the six ingest categories a setup page reports.
const (
	SignalError   = "error"
	SignalProfile = "profile"
	SignalQuery   = "query"
	SignalJob     = "job"
	SignalRelease = "release"
	SignalLog     = "log"
)

// UnknownProject is the single bucket for anything not registered.
const UnknownProject = "_unknown"

// Telemetry is one project's last-seen times, in Unix seconds.
type Telemetry struct {
	ProjectKey   string
	LastErrorAt  int64
	LastProfileAt int64
	LastQueryAt  int64
	LastJobAt    int64
	LastReleaseAt int64
	LastLogAt    int64
	UpdatedAt    int64
}

// Snapshot is one row of the diagnostics table: live counters plus last seen.
type Snapshot struct {
	ProjectKey    string
	Accepted        int64
	RejectedPayload int64
	AuthRejected    int64
	CORSRejected  int64
	RateLimited   int64
	Dropped       int64
	LastErrorAt   int64
	LastProfileAt int64
	LastQueryAt   int64
	LastJobAt     int64
	LastReleaseAt int64
	LastLogAt     int64
	LastAuthRejectAt int64
	LastCORSRejectAt int64
	LastRateLimitAt  int64
	LastRejectedAt   int64
}

type counters struct {
	accepted        atomic.Int64
	rejectedPayload atomic.Int64
	authRejected    atomic.Int64
	corsRejected atomic.Int64
	rateLimited  atomic.Int64
	dropped      atomic.Int64

	lastError    atomic.Int64
	lastProfile  atomic.Int64
	lastQuery    atomic.Int64
	lastJob      atomic.Int64
	lastRelease  atomic.Int64
	lastLog      atomic.Int64
	lastAuth     atomic.Int64
	lastCORS     atomic.Int64
	lastRate     atomic.Int64
	lastRejected atomic.Int64

	// dirty marks the project for the next persistence flush.
	dirty atomic.Bool
}

func (c *counters) mark(signal string, now int64) {
	switch signal {
	case SignalError:
		c.lastError.Store(now)
	case SignalProfile:
		c.lastProfile.Store(now)
	case SignalQuery:
		c.lastQuery.Store(now)
	case SignalJob:
		c.lastJob.Store(now)
	case SignalRelease:
		c.lastRelease.Store(now)
	case SignalLog:
		c.lastLog.Store(now)
	}
}

func (c *counters) telemetry(key string) Telemetry {
	return Telemetry{
		ProjectKey:    key,
		LastErrorAt:   c.lastError.Load(),
		LastProfileAt: c.lastProfile.Load(),
		LastQueryAt:   c.lastQuery.Load(),
		LastJobAt:     c.lastJob.Load(),
		LastReleaseAt: c.lastRelease.Load(),
		LastLogAt:     c.lastLog.Load(),
		UpdatedAt:     time.Now().Unix(),
	}
}

// ProjectMetrics is the process-wide registry. One instance is enough: the
// ingest chain, the flush loop and the web surface all read the same numbers.
type ProjectMetrics struct {
	mu      sync.RWMutex
	known   map[string]bool
	entries map[string]*counters
	unknown *counters
}

func NewProjectMetrics() *ProjectMetrics {
	return &ProjectMetrics{
		known:   map[string]bool{},
		entries: map[string]*counters{},
		unknown: &counters{},
	}
}

// Metrics is the registry the ingest chain and the web surface share.
var Metrics = NewProjectMetrics()

// RegisterProject tracks a project that exists in SQLite. Called on boot, on
// project creation, and nowhere else.
func (m *ProjectMetrics) RegisterProject(key string) {
	if key == "" || key == UnknownProject {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.known[key] = true
	if m.entries[key] == nil {
		m.entries[key] = &counters{}
	}
}

// RemoveProject forgets a deleted project. Its counters go with it.
func (m *ProjectMetrics) RemoveProject(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.known, key)
	delete(m.entries, key)
}

// Hydrate registers every stored project and seeds its last-seen times, so a
// restart keeps "connected, last seen 3 h ago" instead of resetting it.
func (m *ProjectMetrics) Hydrate(keys []string, states map[string]Telemetry) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, key := range keys {
		if key == "" || key == UnknownProject {
			continue
		}
		m.known[key] = true
		if m.entries[key] == nil {
			m.entries[key] = &counters{}
		}
	}
	for key, t := range states {
		c := m.entries[key]
		if c == nil {
			continue
		}
		c.lastError.Store(t.LastErrorAt)
		c.lastProfile.Store(t.LastProfileAt)
		c.lastQuery.Store(t.LastQueryAt)
		c.lastJob.Store(t.LastJobAt)
		c.lastRelease.Store(t.LastReleaseAt)
		c.lastLog.Store(t.LastLogAt)
	}
}

// entry resolves a project to its counters, or to the shared unknown bucket.
// It NEVER allocates a map key, which is the memory DoS guard.
func (m *ProjectMetrics) entry(project string) *counters {
	if project == "" {
		return m.unknown
	}
	if c, ok := m.entries[project]; ok {
		return c
	}
	return m.unknown
}

// Accepted records one stored event and the signal it arrived on.
func (m *ProjectMetrics) Accepted(project, signal string) {
	now := time.Now().Unix()
	c := m.entry(project)
	c.accepted.Add(1)
	c.mark(signal, now)
	c.dirty.Store(true)
}

func (m *ProjectMetrics) AuthRejected(project string) {
	c := m.entry(project)
	c.authRejected.Add(1)
	c.lastAuth.Store(time.Now().Unix())
}

func (m *ProjectMetrics) CORSRejected(project string) {
	c := m.entry(project)
	c.corsRejected.Add(1)
	c.lastCORS.Store(time.Now().Unix())
}

func (m *ProjectMetrics) RateLimited(project string) {
	c := m.entry(project)
	c.rateLimited.Add(1)
	c.lastRate.Store(time.Now().Unix())
}

// PayloadRejected records a request the handler itself refused (malformed
// JSON, an oversized body). It is counted apart from auth, CORS and throttling
// so a broken producer reads as broken, not as "waiting for first event".
func (m *ProjectMetrics) PayloadRejected(project string) {
	c := m.entry(project)
	c.rejectedPayload.Add(1)
	c.lastRejected.Store(time.Now().Unix())
}

func (m *ProjectMetrics) Dropped(project string) {
	m.entry(project).dropped.Add(1)
}

// Tracked reports how many named projects are held. Guard 5 asserts it never
// grows past the registered set.
func (m *ProjectMetrics) Tracked() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries)
}

// Snapshot lists every tracked project plus the unknown bucket, sorted.
func (m *ProjectMetrics) Snapshot() []Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]Snapshot, 0, len(m.entries)+1)
	add := func(key string, c *counters) {
		out = append(out, Snapshot{
			ProjectKey:    key,
			Accepted:        c.accepted.Load(),
			RejectedPayload: c.rejectedPayload.Load(),
			AuthRejected:    c.authRejected.Load(),
			CORSRejected:  c.corsRejected.Load(),
			RateLimited:   c.rateLimited.Load(),
			Dropped:       c.dropped.Load(),
			LastErrorAt:   c.lastError.Load(),
			LastProfileAt: c.lastProfile.Load(),
			LastQueryAt:   c.lastQuery.Load(),
			LastJobAt:     c.lastJob.Load(),
			LastReleaseAt: c.lastRelease.Load(),
			LastLogAt:     c.lastLog.Load(),
			LastAuthRejectAt: c.lastAuth.Load(),
			LastCORSRejectAt: c.lastCORS.Load(),
			LastRateLimitAt:  c.lastRate.Load(),
			LastRejectedAt:   c.lastRejected.Load(),
		})
	}
	for key, c := range m.entries {
		add(key, c)
	}
	add(UnknownProject, m.unknown)
	sort.Slice(out, func(i, j int) bool { return out[i].ProjectKey < out[j].ProjectKey })
	return out
}

// Dirty returns the projects whose last-seen moved since the last flush, then
// clears the flags. The caller persists exactly these.
func (m *ProjectMetrics) Dirty() []Telemetry {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]Telemetry, 0, len(m.entries))
	for key, c := range m.entries {
		if !c.dirty.Swap(false) {
			continue
		}
		out = append(out, c.telemetry(key))
	}
	return out
}
