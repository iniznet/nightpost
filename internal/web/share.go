package web

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/store"
)

// S4: revocable read-only client share links.
//
// A share link is a capability, not a session. The token lives only in the URL
// and in the client's hands; the server stores its SHA-256. Every request under
// /share/ builds a synthetic read-only AccessScope and is served by the SAME
// handlers as the signed-in app, so the tenancy guards cannot drift: a foreign
// id answers 404 through the code that already does it.

const sharePrefix = "/share/"

// A token is 43 base64url characters. Anything longer is not a token.
const shareMaxTokenLen = 64

const shareTouch = 300

func newShareToken() (string, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	return token, shareTokenHash(token), nil
}

func shareTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// sharePath turns an internal path into its public share path.
func sharePath(token, path string) string {
	if path == "" || path == "/" {
		return sharePrefix + token
	}
	return sharePrefix + token + path
}

// shareScope builds the read-only scope one link carries: exactly one org,
// exactly the projects the link allows, viewer role so no template renders a
// mutating control, and a share flag so links and the header change shape.
func (s *server) shareScope(link store.ShareLink) (*AccessScope, error) {
	orgs, err := s.st.ListOrgs()
	if err != nil {
		return nil, err
	}
	var org store.Org
	for _, o := range orgs {
		if o.ID == link.OrgID {
			org = o
			break
		}
	}
	if org.ID == 0 {
		return nil, store.ErrShareLinkNotFound
	}

	keys, err := s.st.ProjectsInOrg(org.ID)
	if err != nil {
		return nil, err
	}
	if link.ProjectKey != "" {
		found := false
		for _, k := range keys {
			if k == link.ProjectKey {
				found = true
				break
			}
		}
		if !found {
			// The project left the org after the link was minted: the link is dead.
			return nil, store.ErrShareLinkNotFound
		}
		keys = []string{link.ProjectKey}
	}

	sc := &AccessScope{
		Email:            "share:" + link.Label,
		Orgs:             []store.UserOrg{{OrgID: org.ID, Name: org.Name, Slug: org.Slug, Role: store.RoleViewer}},
		projects:      make(map[string]bool, len(keys)),
		projectsByOrg: map[int64][]string{org.ID: keys},
	}
	for _, k := range keys {
		sc.projects[k] = true
	}
	return sc, nil
}

// shareHandler is mounted at /share/ BEFORE the auth gate. It answers 405 for a
// write, 404 for anything it cannot prove, and adds the three headers that keep
// a capability URL out of caches, referrers and search indexes.
func (s *server) shareHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Robots-Tag", "noindex, nofollow")

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			h.Set("Allow", "GET, HEAD")
			http.Error(w, "read-only share", http.StatusMethodNotAllowed)
			return
		}

		rest := strings.TrimPrefix(r.URL.Path, sharePrefix)
		token, sub, _ := strings.Cut(rest, "/")
		if token == "" || len(token) > shareMaxTokenLen {
			http.NotFound(w, r)
			return
		}

		hash := shareTokenHash(token)
		link, err := s.st.ShareLinkByHash(hash)
		if err != nil || subtle.ConstantTimeCompare([]byte(link.TokenHash), []byte(hash)) != 1 {
			http.NotFound(w, r)
			return
		}

		sc, err := s.shareScope(link)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		sc.shareToken = token

		// Debounced: a wall display refreshing every few seconds must not turn
		// reads into writes on the single SQLite writer.
		if err := s.st.TouchShareLink(link.ID, time.Now().Unix()); err != nil {
			log.Printf("share touch %d: %v", link.ID, err)
		}

		path := "/" + strings.TrimPrefix(sub, "/")
		if sub == "" {
			path = "/"
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = path
		r2.URL.RawPath = ""
		inner.ServeHTTP(w, withAccessScope(r2, sc))
	})
}

// registerShareRoutes mounts the allowlisted read views. Every entry is a GET on
// the same handler the signed-in app uses; nothing mutating is reachable, and a
// path not listed here answers 404 through the mux.
func (s *server) registerShareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", s.handleDashboard)
	mux.HandleFunc("GET /issues", s.handleIssues)
	mux.HandleFunc("GET /issues/{id}", s.handleIssueDetail)
	mux.HandleFunc("GET /performance", s.handleJourneys)
	mux.HandleFunc("GET /performance/routes", s.handleRouteList)
	mux.HandleFunc("GET /performance/routes/{id}", s.handleRouteByID)
	mux.HandleFunc("GET /performance/requests/{trace}", s.handleRequest)
	mux.HandleFunc("GET /jobs", s.handleJobs)
	mux.HandleFunc("GET /jobs/{kind}/{name}", s.handleJobDetail)
	mux.HandleFunc("GET /releases", s.handleReleases)
	mux.HandleFunc("GET /digest", s.handleDigest)
}

// shareTarget is the org and toolbar a management action applies to. It answers
// the response itself when the caller may not manage that org's links.
func (s *server) shareTarget(w http.ResponseWriter, r *http.Request) (store.Org, toolbar, bool) {
	t, ok := s.scopedToolbar(w, r)
	if !ok {
		return store.Org{}, t, false
	}
	orgID := s.orgID(t)
	if orgID == 0 {
		http.NotFound(w, r)
		return store.Org{}, t, false
	}
	// A form may name an org. It must already be the one the scope resolved:
	// the field is never what widens the scope, and naming another org is 404.
	_ = r.ParseForm()
	if named := strings.TrimSpace(r.FormValue("org")); named != "" && named != t.Org {
		http.NotFound(w, r)
		return store.Org{}, t, false
	}
	if !accessScope(r).canWriteOrg(orgID) {
		s.failStatus(w, r, http.StatusForbidden, "only an owner or admin can manage share links")
		return store.Org{}, t, false
	}
	orgs, err := s.st.ListOrgs()
	if err != nil {
		s.fail(w, r, err)
		return store.Org{}, t, false
	}
	for _, o := range orgs {
		if o.ID == orgID {
			return o, t, true
		}
	}
	http.NotFound(w, r)
	return store.Org{}, t, false
}

// handleShareCreate mints a link and renders the full URL ONCE. The token is
// never stored in the page, in a redirect, or in the audit log.
func (s *server) handleShareCreate(w http.ResponseWriter, r *http.Request) {
	org, _, ok := s.shareTarget(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}

	label := strings.TrimSpace(r.FormValue("label"))
	projectKey := strings.TrimSpace(r.FormValue("project_key"))
	ttlDays, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("ttl_days")))
	switch ttlDays {
	case 7, 30, 90:
	default:
		ttlDays = 0
	}

	if label == "" {
		s.renderOrgs(w, r, map[string]any{"ShareError": "A label is required."})
		return
	}
	if projectKey != "" && !accessScope(r).projectInOrg(projectKey, org.ID) {
		http.NotFound(w, r)
		return
	}

	token, hash, err := newShareToken()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	expiresAt := int64(0)
	if ttlDays > 0 {
		expiresAt = time.Now().AddDate(0, 0, ttlDays).Unix()
	}

	id, err := s.st.CreateShareLink(org.ID, projectKey, label, hash, accessScope(r).Email, expiresAt)
	if err != nil {
		s.renderOrgs(w, r, map[string]any{"ShareError": err.Error()})
		return
	}

	// The audit line names the link, never the credential.
	scope := "org"
	if projectKey != "" {
		scope = "project=" + projectKey
	}
	if err := s.st.RecordAdminAction(accessScope(r).Email, "share.create",
		fmt.Sprintf("share:%d", id), fmt.Sprintf("org=%s %s label=%q", org.Slug, scope, label)); err != nil {
		log.Printf("admin action share.create: %v", err)
	}

	url := sharePath(token, "/")
	if base, _ := s.st.Setting(store.SettingAlertsBaseURL); strings.TrimSpace(base) != "" {
		url = strings.TrimRight(strings.TrimSpace(base), "/") + sharePath(token, "/")
	}

	s.renderOrgs(w, r, map[string]any{
		"ShareURL":  url,
		"ShareNote": "Copy it now: the full link is shown once and never again.",
	})
}

// handleShareRevoke revokes one link, scoped to the caller's org.
func (s *server) handleShareRevoke(w http.ResponseWriter, r *http.Request) {
	org, _, ok := s.shareTarget(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("id")), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := s.st.RevokeShareLink(org.ID, id, time.Now().Unix()); err != nil {
		if errors.Is(err, store.ErrShareLinkNotFound) {
			http.NotFound(w, r)
			return
		}
		s.fail(w, r, err)
		return
	}
	if err := s.st.RecordAdminAction(accessScope(r).Email, "share.revoke",
		fmt.Sprintf("share:%d", id), "org="+org.Slug); err != nil {
		log.Printf("admin action share.revoke: %v", err)
	}
	http.Redirect(w, r, "/orgs", http.StatusSeeOther)
}
