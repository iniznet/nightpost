package web

import (
	"log"
	"sort"

	"github.com/iniznet/nightpost/internal/store"
)

// The three keyset screens read one project or a whole set through the same
// helpers. A single key takes today's exact store call, so a single-project org
// renders byte-identically and the golden pages cannot move (#33).

func issueSparklines(st *store.Store, t toolbar, hours int) (map[int64][]int64, error) {
	if t.AllProjects {
		return st.IssueSparklinesForProjects(t.Projects, hours)
	}
	return st.IssueSparklines(t.Project, hours)
}

func issueLevels(st *store.Store, t toolbar, typ string) ([]store.LevelCount, error) {
	if t.AllProjects {
		return st.LevelsForProjects(t.Projects, typ)
	}
	return st.Levels(t.Project, typ)
}

func issueLogLevels(st *store.Store, t toolbar) ([]store.LevelCount, error) {
	if t.AllProjects {
		return st.LogLevelsForProjects(t.Projects)
	}
	return st.LogLevels(t.Project)
}

func latestRelease(st *store.Store, t toolbar) (*store.ReleaseMark, error) {
	if t.AllProjects {
		return st.LatestReleaseForProjects(t.Projects, t.Env)
	}
	return st.LatestRelease(t.Project, t.Env)
}

// Set-aware wrappers for the leaderboard screens. A single key calls today's
// exact store function, so a single-project org keeps its SQL and its latency.
func queryLeaderboard(st *store.Store, t toolbar, hours, limit int) ([]store.QueryAgg, error) {
	if t.AllProjects {
		return st.QueryLeaderboardForProjects(t.Projects, hours, limit)
	}
	return st.QueryLeaderboard(t.Project, hours, limit)
}

func jobLeaderboard(st *store.Store, f perfFilter, hours, limit int) ([]store.JobAgg, error) {
	if f.AllProjects {
		return st.JobLeaderboardForProjects(f.Projects, hours, limit)
	}
	return st.JobLeaderboard(f.Project, hours, limit)
}

// spanlessProfiles sums the unattributed-request counter across a set; a count
// is additive, so per-project calls give the merged answer.
func spanlessProfiles(st *store.Store, f perfFilter) (int64, error) {
	if !f.AllProjects {
		return st.SpanlessProfiles(f.Project, f.Hours())
	}
	var total int64
	for _, p := range f.Projects {
		n, err := st.SpanlessProfiles(p, f.Hours())
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// Set-aware wrappers for the performance list pages. A single key calls today's
// exact store function, so a single-project org keeps its SQL and its latency.
func journeysFor(st *store.Store, f perfFilter, entryKind string, limit int) ([]store.Journey, error) {
	if f.AllProjects {
		return st.JourneysForProjects(f.Projects, entryKind, limit)
	}
	return st.Journeys(f.Project, entryKind, limit)
}

func routeIndex(st *store.Store, f perfFilter, hours, limit int) ([]store.RouteIndexRow, error) {
	if f.AllProjects {
		return st.RouteIndexForProjects(f.Projects, hours, limit)
	}
	return st.RouteIndex(f.Project, hours, limit)
}

func requestStats(st *store.Store, f perfFilter, hours int) (count int64, p50, p95 float64, routes []store.RouteStat, err error) {
	if f.AllProjects {
		return st.RequestStatsForProjects(f.Projects, hours)
	}
	return st.RequestStats(f.Project, hours)
}

func requestP95Delta(st *store.Store, f perfFilter, hours int) (store.LatencyDelta, error) {
	if f.AllProjects {
		return st.RequestP95DeltaForProjects(f.Projects, hours)
	}
	return st.RequestP95Delta(f.Project, hours)
}

// serviceNames lists the services the filter bar offers. A set page fans out one
// project at a time instead of calling Services(""), because an empty project
// there means every tenant (#33). An unrestricted caller with no named project
// keeps the old meaning: every service in the install.
func (s *server) serviceNames(f perfFilter) []string {
	seen := map[string]bool{}
	add := func(list []store.Service) {
		for _, svc := range list {
			seen[svc.Name] = true
		}
	}
	if projects := f.projectFilter(); projects != nil {
		for _, p := range projects {
			list, err := s.st.Services(p)
			if err != nil {
				log.Printf("services %q: %v", p, err)
				continue
			}
			add(list)
		}
	} else {
		list, err := s.st.Services("")
		if err != nil {
			log.Printf("services: %v", err)
			return nil
		}
		add(list)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
