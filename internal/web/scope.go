package web

import (
	"context"
	"net/http"
	"sort"

	"github.com/iniznet/nightpost/internal/store"
)

// AccessScope is the authorization state one request carries: who the caller is,
// which orgs they belong to, and the exact project keys they may see. It is
// resolved once, in Auth.Gate, and read from the request context afterwards.
//
// Nothing here is ever read from a form field or a query value. The URL carries
// a REQUEST for a scope; this type is what decides whether that request is
// allowed, and the answer is 404 rather than 403 when it is not — a 403 would
// confirm that a foreign org or project exists.
type AccessScope struct {
	UserID       int64
	Email        string
	IsSuperadmin bool
	Orgs         []store.UserOrg

	projects      map[string]bool
	projectsByOrg map[int64][]string

	// shareToken is set only on a /share/ request. It puts every link and the
	// header into share shape (S4).
	shareToken string
}

// newAccessScope loads a user's orgs and, through them, the project keys the
// user may see. A super-admin loads no project list: its scope is every org, and
// an empty map would read as "no project" rather than "no restriction".
func newAccessScope(st *store.Store, u *store.User) (*AccessScope, error) {
	sc := &AccessScope{
		UserID: u.ID, Email: u.Email, IsSuperadmin: u.IsSuperadmin,
		projects: map[string]bool{}, projectsByOrg: map[int64][]string{},
	}
	if u.IsSuperadmin {
		return sc, nil
	}
	orgs, err := st.UserOrgs(u.ID)
	if err != nil {
		return nil, err
	}
	sc.Orgs = orgs
	for _, o := range orgs {
		keys, err := st.ProjectsInOrg(o.OrgID)
		if err != nil {
			return nil, err
		}
		sort.Strings(keys)
		sc.projectsByOrg[o.OrgID] = keys
		for _, k := range keys {
			sc.projects[k] = true
		}
	}
	return sc, nil
}

// scopeKey is the context key; a private struct type cannot collide with any
// other package's key.
type scopeKey struct{}

func withAccessScope(r *http.Request, sc *AccessScope) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), scopeKey{}, sc))
}

// accessScope returns the caller's scope. A nil scope means the install runs
// without a login (Register accepts a nil Auth), which the tests rely on: such
// an install is unrestricted exactly like a super-admin.
func accessScope(r *http.Request) *AccessScope {
	sc, _ := r.Context().Value(scopeKey{}).(*AccessScope)
	return sc
}

// unrestricted reports whether the caller is instance-wide.
func (a *AccessScope) unrestricted() bool { return a == nil || a.IsSuperadmin }

// canSeeProject reports whether one project key is inside the scope.
func (a *AccessScope) canSeeProject(key string) bool {
	if a.unrestricted() {
		return true
	}
	if key == "" {
		return false
	}
	return a.projects[key]
}

// projectsForOrg lists the keys one org owns, in stable order.
func (a *AccessScope) projectsForOrg(orgID int64) []string {
	if a == nil {
		return nil
	}
	return a.projectsByOrg[orgID]
}

// orgBySlug resolves the toolbar's org for this caller. An empty slug means the
// caller's first assigned org, which is the documented default: hardcoding the
// Default org would show a client an org they do not belong to.
func (a *AccessScope) orgBySlug(slug string) (store.UserOrg, bool) {
	if len(a.Orgs) == 0 {
		return store.UserOrg{}, false
	}
	if slug == "" {
		return a.Orgs[0], true
	}
	for _, o := range a.Orgs {
		if o.Slug == slug {
			return o, true
		}
	}
	return store.UserOrg{}, false
}

// projectInOrg reports whether one key belongs to one org the caller holds.
func (a *AccessScope) projectInOrg(key string, orgID int64) bool {
	for _, k := range a.projectsForOrg(orgID) {
		if k == key {
			return true
		}
	}
	return false
}

// roleForProject returns the caller's best role on the org that owns a project.
func (a *AccessScope) roleForProject(key string) string {
	if a == nil {
		return ""
	}
	for _, o := range a.Orgs {
		if a.projectInOrg(key, o.OrgID) {
			return o.Role
		}
	}
	return ""
}

// canWriteProject reports whether the caller may change one project's
// configuration: a super-admin, or an owner/admin of the org that owns it.
func (a *AccessScope) canWriteProject(key string) bool {
	if a.unrestricted() {
		return true
	}
	switch a.roleForProject(key) {
	case store.RoleOwner, store.RoleAdmin:
		return true
	}
	return false
}

// canWriteAny reports whether the caller may write anything at all. It drives
// the templates: a viewer renders no mutating control, and the backend answers
// 403 whether or not the control was rendered.
func (a *AccessScope) canWriteAny() bool {
	if a.unrestricted() {
		return true
	}
	for _, o := range a.Orgs {
		if o.Role == store.RoleOwner || o.Role == store.RoleAdmin {
			return true
		}
	}
	return false
}

// canWriteOrg reports whether the caller may change one org's settings: a
// super-admin, or an owner/admin of that org. A viewer never may.
func (a *AccessScope) canWriteOrg(orgID int64) bool {
	if a.unrestricted() {
		return true
	}
	for _, o := range a.Orgs {
		if o.OrgID == orgID && (o.Role == store.RoleOwner || o.Role == store.RoleAdmin) {
			return true
		}
	}
	return false
}

// isOwnerOf reports whether the caller owns one org (member management).
func (a *AccessScope) isOwnerOf(orgID int64) bool {
	if a.unrestricted() {
		return true
	}
	for _, o := range a.Orgs {
		if o.OrgID == orgID && o.Role == store.RoleOwner {
			return true
		}
	}
	return false
}

// ownsAnyOrg reports whether the caller owns at least one org, which is what
// opens the Organisations page for a non-super-admin.
func (a *AccessScope) ownsAnyOrg() bool {
	if a.unrestricted() {
		return true
	}
	for _, o := range a.Orgs {
		if o.Role == store.RoleOwner {
			return true
		}
	}
	return false
}

// visibleOrgs filters the full org list down to the caller's orgs, preserving
// the caller's order and their role.
func (a *AccessScope) visibleOrgs(all []store.Org) []store.Org {
	if a.unrestricted() {
		return all
	}
	out := make([]store.Org, 0, len(a.Orgs))
	for _, want := range a.Orgs {
		for _, o := range all {
			if o.ID == want.OrgID {
				out = append(out, o)
				break
			}
		}
	}
	return out
}

// scopeToolbar resolves a parsed toolbar against the caller's scope. It writes
// the response itself and returns false when the request names something the
// caller may not see.
func (s *server) scopeToolbar(w http.ResponseWriter, r *http.Request, t toolbar) (toolbar, bool) {
	return s.scopeToolbarOpts(w, r, t, false, false)
}

// scopedToolbarMulti resolves like scopedToolbar and lets a screen that can read
// a project set opt into it. It is opt-in because most screens still pass the
// single project into a query, and an empty project there means every tenant.
func (s *server) scopedToolbarMulti(w http.ResponseWriter, r *http.Request) (toolbar, bool) {
	t, ok := s.scopeToolbarOpts(w, r, parseToolbar(r.URL.Query()), true, false)
	if ok {
		if sc := accessScope(r); sc != nil {
			t.Share = sc.shareToken
		}
	}
	return t, ok
}

// scopedConfigure resolves the scope for a CONFIGURE page: one that reads
// org-level state or creates the org's first project.
//
// An org with no projects must reach these pages, because creating that first
// project is exactly what the sealed empty state would otherwise block (#44).
// The opt-in is per handler on purpose: a telemetry handler cannot inherit it by
// accident, so the empty-state seal stays exactly as wide as it was.
func (s *server) scopedConfigure(w http.ResponseWriter, r *http.Request) (toolbar, bool) {
	t, ok := s.scopeToolbarOpts(w, r, parseToolbar(r.URL.Query()), false, true)
	if ok {
		if sc := accessScope(r); sc != nil {
			t.Share = sc.shareToken
		}
	}
	return t, ok
}

func (s *server) scopeToolbarOpts(w http.ResponseWriter, r *http.Request, t toolbar, allowAll, allowEmptyOrg bool) (toolbar, bool) {
	sc := accessScope(r)
	if sc.unrestricted() {
		return t, true
	}
	if len(sc.Orgs) == 0 {
		s.failStatus(w, r, http.StatusForbidden, "this account belongs to no organisation yet — ask an operator for access")
		return t, false
	}
	org, ok := sc.orgBySlug(t.Org)
	if !ok {
		http.NotFound(w, r)
		return t, false
	}
	t.Org = org.Slug
	// An org with no projects owns no rows, so there is nothing to filter. The
	// legacy queries read an empty project as "every tenant", so this state is
	// answered here and never reaches a handler (#33).
	keys := sc.projectsForOrg(org.OrgID)
	if len(keys) == 0 {
		if !allowEmptyOrg {
			s.renderNoProjects(w)
			return t, false
		}
		// A configure page needs the ORG, never a project: t.Org stays set and
		// t.Project stays empty. Every list on those pages filters through
		// projectScope(t) (ProjectsInOrg -> empty) or canSeeProject, so an empty
		// project string here can never read as "every tenant".
		t.Project, t.Projects, t.AllProjects = "", nil, false
		return t, true
	}
	// "all" is the selector's native spelling for the empty value.
	t.MultiProject = allowAll && len(keys) > 1
	switch {
	case t.MultiProject && (t.Project == "" || t.Project == "all"):
		// The screen reads the whole set. Project stays empty and the query
		// binds Projects, so no legacy predicate ever sees an empty string.
		t.Project, t.Projects, t.AllProjects = "", keys, true
	case t.Project == "" || t.Project == "all":
		t.Project = keys[0]
	case !sc.projectInOrg(t.Project, org.OrgID):
		http.NotFound(w, r)
		return t, false
	}
	return t, true
}

// scopedToolbar parses and resolves the page context in one call.
func (s *server) scopedToolbar(w http.ResponseWriter, r *http.Request) (toolbar, bool) {
	t, ok := s.scopeToolbar(w, r, parseToolbar(r.URL.Query()))
	if ok {
		if sc := accessScope(r); sc != nil {
			t.Share = sc.shareToken
		}
	}
	return t, ok
}

// scopedPerfMulti is scopedPerf for a screen that can read a project set.
func (s *server) scopedPerfMulti(w http.ResponseWriter, r *http.Request) (perfFilter, bool) {
	f := parsePerfFilter(r.URL.Query())
	t, ok := s.scopeToolbarOpts(w, r, f.toolbar, true, false)
	if !ok {
		return f, false
	}
	if sc := accessScope(r); sc != nil {
		t.Share = sc.shareToken
	}
	f.toolbar = t
	return f, true
}

// scopedPerf is the same contract for the performance filter bar.
func (s *server) scopedPerf(w http.ResponseWriter, r *http.Request) (perfFilter, bool) {
	f := parsePerfFilter(r.URL.Query())
	t, ok := s.scopeToolbar(w, r, f.toolbar)
	if !ok {
		return f, false
	}
	if sc := accessScope(r); sc != nil {
		t.Share = sc.shareToken
	}
	f.toolbar = t
	return f, true
}

// requireSuperadmin answers 403 for anything less than an instance admin.
func (s *server) requireSuperadmin(w http.ResponseWriter, r *http.Request) bool {
	if accessScope(r).unrestricted() {
		return true
	}
	s.failStatus(w, r, http.StatusForbidden, "super-admin only")
	return false
}

// requireProjectWrite answers 403 unless the caller may change one project's
// configuration. A viewer never may; a foreign project never may.
func (s *server) requireProjectWrite(w http.ResponseWriter, r *http.Request, project string) bool {
	if accessScope(r).canWriteProject(project) {
		return true
	}
	s.failStatus(w, r, http.StatusForbidden, "your role cannot change this project")
	return false
}

// requireOrgWrite answers 403 unless the caller may change one org's settings.
func (s *server) requireOrgWrite(w http.ResponseWriter, r *http.Request, orgID int64) bool {
	if accessScope(r).canWriteOrg(orgID) {
		return true
	}
	s.failStatus(w, r, http.StatusForbidden, "only an owner or admin can change this")
	return false
}

// requireOwner answers 403 unless the caller owns the org (or is a super-admin).
func (s *server) requireOwner(w http.ResponseWriter, r *http.Request, orgID int64) bool {
	if accessScope(r).isOwnerOf(orgID) {
		return true
	}
	s.failStatus(w, r, http.StatusForbidden, "only an org owner can manage members")
	return false
}
