package store

import (
	"sort"
	"strings"
)

// projectInClause renders a project predicate bound to the given keys. It fails
// closed: no keys means no rows, never an unfiltered read. The single-key form
// is spelled exactly like the legacy predicate so one project keeps its index
// plan and its latency (#33).
func projectInClause(col string, projects []string) (string, []any) {
	switch len(projects) {
	case 0:
		return "1 = 0", nil
	case 1:
		return col + " = ?", []any{projects[0]}
	}
	marks := make([]string, len(projects))
	args := make([]any, len(projects))
	for i, p := range projects {
		marks[i] = "?"
		args[i] = p
	}
	return col + " IN (" + strings.Join(marks, ",") + ")", args
}

// IssueTotalForProjects counts open issues across a project set. A count is
// additive, so one call per project gives the same answer as one merged query
// without touching SQL the golden pages depend on.
func (s *Store) IssueTotalForProjects(projects []string) (int64, error) {
	var total int64
	for _, p := range projects {
		n, err := s.IssueTotal(p)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// LevelsForProjects sums a level facet across a project set, keeping the order
// the first project reported so the rendering stays deterministic.
func (s *Store) LevelsForProjects(projects []string, typ string) ([]LevelCount, error) {
	return mergeLevelCounts(len(projects), func(i int) ([]LevelCount, error) {
		return s.Levels(projects[i], typ)
	})
}

// LogLevelsForProjects is the log facet of the same merge.
func (s *Store) LogLevelsForProjects(projects []string) ([]LevelCount, error) {
	return mergeLevelCounts(len(projects), func(i int) ([]LevelCount, error) {
		return s.LogLevels(projects[i])
	})
}

func mergeLevelCounts(n int, get func(int) ([]LevelCount, error)) ([]LevelCount, error) {
	if n == 0 {
		return nil, nil
	}
	var out []LevelCount
	at := map[string]int{}
	for i := 0; i < n; i++ {
		list, err := get(i)
		if err != nil {
			return nil, err
		}
		for _, lc := range list {
			if j, ok := at[lc.Level]; ok {
				out[j].Count += lc.Count
				continue
			}
			at[lc.Level] = len(out)
			out = append(out, lc)
		}
	}
	return out, nil
}

// IssueSparklinesForProjects merges per-hour counts across a project set. Issue
// ids are globally unique, so a merge only ever sums rows that landed in
// different windows.
func (s *Store) IssueSparklinesForProjects(projects []string, hours int) (map[int64][]int64, error) {
	if len(projects) == 0 {
		return map[int64][]int64{}, nil
	}
	if len(projects) == 1 {
		return s.IssueSparklines(projects[0], hours)
	}
	out := map[int64][]int64{}
	for _, p := range projects {
		part, err := s.IssueSparklines(p, hours)
		if err != nil {
			return nil, err
		}
		for id, series := range part {
			dst := out[id]
			if dst == nil {
				dst = make([]int64, len(series))
				out[id] = dst
			}
			for i, v := range series {
				if i < len(dst) {
					dst[i] += v
				}
			}
		}
	}
	return out, nil
}

// LatestReleaseForProjects answers the newest release in a project set. A merged
// "new since release" mark only needs the most recent one, because anything
// older would hide rows the reader asked to see.
func (s *Store) LatestReleaseForProjects(projects []string, env string) (*ReleaseMark, error) {
	if len(projects) == 0 {
		return nil, nil
	}
	var newest *ReleaseMark
	for _, p := range projects {
		mark, err := s.LatestRelease(p, env)
		if err != nil {
			return nil, err
		}
		if mark != nil && (newest == nil || mark.At.After(newest.At)) {
			newest = mark
		}
	}
	return newest, nil
}

// QueryLeaderboardForProjects merges the slowest queries of a project set: one
// call per project, then the global top N. A per-project LIMIT is safe because
// the merged answer is taken from each project's own best rows.
func (s *Store) QueryLeaderboardForProjects(projects []string, hours, limit int) ([]QueryAgg, error) {
	if len(projects) == 1 {
		return s.QueryLeaderboard(projects[0], hours, limit)
	}
	var out []QueryAgg
	for _, p := range projects {
		rows, err := s.QueryLeaderboard(p, hours, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TotalMs != out[j].TotalMs {
			return out[i].TotalMs > out[j].TotalMs
		}
		return out[i].Count > out[j].Count
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// JobLeaderboardForProjects is the same merge for jobs, ordered by the latest
// run so a quiet project never hides a busy one.
func (s *Store) JobLeaderboardForProjects(projects []string, hours, limit int) ([]JobAgg, error) {
	if len(projects) == 1 {
		return s.JobLeaderboard(projects[0], hours, limit)
	}
	var out []JobAgg
	for _, p := range projects {
		rows, err := s.JobLeaderboard(p, hours, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].LastRunAt.After(out[j].LastRunAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ReleasesWithHealthForProjects merges release lists newest first across a set.
func (s *Store) ReleasesWithHealthForProjects(projects []string, limit int) ([]ReleaseHealth, error) {
	if len(projects) == 1 {
		return s.ReleasesWithHealth(projects[0], limit)
	}
	var out []ReleaseHealth
	for _, p := range projects {
		rows, err := s.ReleasesWithHealth(p, limit)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}
