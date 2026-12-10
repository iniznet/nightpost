package store

import "time"

// ResolvedIssuesSince lists the org's issues closed inside the window, newest
// first, each with the latest issue.resolve note. Bounded by the org's projects,
// so a digest can never carry another tenant's title.
func (s *Store) ResolvedIssuesSince(orgID int64, since int64, limit int) ([]ResolvedIssue, error) {
	projects, err := s.ProjectsInOrg(orgID)
	if err != nil || len(projects) == 0 {
		return nil, err
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	clause, args := projectClause(projects)
	q := append([]any{since}, args...)
	q = append(q, limit)

	rows, err := s.rdb.Query(`SELECT i.id, i.project_key, i.title, i.resolved_at,
		COALESCE((SELECT a.detail FROM admin_actions a
			WHERE a.target = 'issue:' || i.id AND a.action = 'issue.resolve'
			ORDER BY a.created_at DESC, a.id DESC LIMIT 1), '')
		FROM issues i
		WHERE i.resolved = 1 AND i.resolved_at >= ?`+clause+`
		ORDER BY i.resolved_at DESC LIMIT ?`, q...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ResolvedIssue
	for rows.Next() {
		var r ResolvedIssue
		var at int64
		if err := rows.Scan(&r.ID, &r.Project, &r.Title, &at, &r.Note); err != nil {
			return nil, err
		}
		r.ResolvedAt = time.Unix(at, 0)
		out = append(out, r)
	}
	return out, rows.Err()
}
