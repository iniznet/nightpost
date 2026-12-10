package web

import (
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/iniznet/nightpost/internal/store"
)

// Member management under Configure ▸ Organisations. An org owner manages the
// memberships of their OWN orgs; a super-admin manages every one. Every handler
// resolves the org from the form and asks the scope, because the role lives on a
// membership row and a route cannot carry it.
//
// Each accepted change leaves an audit line. A refusal is not recorded as a
// success: only the completion is written, so the log cannot claim a membership
// that was never created.

// memberOrg resolves the form's org and proves the caller owns it.
func (s *server) memberOrg(w http.ResponseWriter, r *http.Request) (store.Org, bool) {
	org, err := s.st.OrgBySlug(strings.TrimSpace(r.FormValue("org")))
	if err != nil {
		s.failStatus(w, r, http.StatusNotFound, "org not found")
		return store.Org{}, false
	}
	if !s.requireOwner(w, r, org.ID) {
		return store.Org{}, false
	}
	return org, true
}

// handleMemberCreate creates a client account with one membership. The account is
// never a super-admin and never joins the Default org.
func (s *server) handleMemberCreate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin member create rejected", http.StatusForbidden)
		return
	}
	org, ok := s.memberOrg(w, r)
	if !ok {
		return
	}
	email := normalizeEmail(r.FormValue("email"))
	password := r.FormValue("password")
	role := strings.TrimSpace(r.FormValue("role"))
	if role == "" {
		role = store.RoleViewer
	}
	if !validEmail(email) {
		s.renderOrgs(w, r, map[string]any{"Error": "A valid email is required."})
		return
	}
	if len(password) < 10 {
		s.renderOrgs(w, r, map[string]any{"Error": "Password must be at least 10 characters."})
		return
	}
	if !store.ValidOrgRole(role) {
		s.renderOrgs(w, r, map[string]any{"Error": "Unknown role " + role})
		return
	}
	// An owner may not mint another owner: promoting a peer is how a tenant would
	// hand itself the one role that can undo the operator's own changes.
	if role == store.RoleOwner && !accessScope(r).unrestricted() {
		s.failStatus(w, r, http.StatusForbidden, "only a super-admin can grant owner")
		return
	}
	if _, err := s.st.CreateOrgUser(email, password, org.ID, role); err != nil {
		s.renderOrgs(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "org.member.create", org.Slug, email+" as "+role)
	log.Printf("member %q added to org %q as %s", email, org.Slug, role)
	w.Header().Set("Cache-Control", "no-store")
	s.renderOrgs(w, r, map[string]any{"Flash": "Added " + email + " to " + org.Name + " as " + role})
}

// handleMemberRole changes one membership's role. The store revokes that user's
// sessions, so a downgrade applies on their next request rather than at expiry.
func (s *server) handleMemberRole(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin role change rejected", http.StatusForbidden)
		return
	}
	org, ok := s.memberOrg(w, r)
	if !ok {
		return
	}
	userID, err := strconv.ParseInt(r.FormValue("user"), 10, 64)
	if err != nil || userID <= 0 {
		s.failStatus(w, r, http.StatusBadRequest, "bad user id")
		return
	}
	role := strings.TrimSpace(r.FormValue("role"))
	if !store.ValidOrgRole(role) {
		s.failStatus(w, r, http.StatusBadRequest, "unknown role")
		return
	}
	if role == store.RoleOwner && !accessScope(r).unrestricted() {
		s.failStatus(w, r, http.StatusForbidden, "only a super-admin can grant owner")
		return
	}
	if err := s.st.UpdateOrgMemberRole(org.ID, userID, role); err != nil {
		s.renderOrgs(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "org.member.role", org.Slug, strconv.FormatInt(userID, 10)+" -> "+role)
	w.Header().Set("Cache-Control", "no-store")
	s.renderOrgs(w, r, map[string]any{"Flash": "Role updated in " + org.Name})
}

// handleMemberRemove drops one membership and revokes that user's sessions.
func (s *server) handleMemberRemove(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin member removal rejected", http.StatusForbidden)
		return
	}
	org, ok := s.memberOrg(w, r)
	if !ok {
		return
	}
	userID, err := strconv.ParseInt(r.FormValue("user"), 10, 64)
	if err != nil || userID <= 0 {
		s.failStatus(w, r, http.StatusBadRequest, "bad user id")
		return
	}
	// An owner removing their own last membership would lock themselves out of the
	// org they just managed; refusing is kinder than a silent 404 on every page.
	if userID == accessScope(r).UserID {
		s.failStatus(w, r, http.StatusForbidden, "you cannot remove your own membership")
		return
	}
	if err := s.st.RemoveOrgMember(org.ID, userID); err != nil {
		s.renderOrgs(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "org.member.remove", org.Slug, strconv.FormatInt(userID, 10))
	w.Header().Set("Cache-Control", "no-store")
	s.renderOrgs(w, r, map[string]any{"Flash": "Membership removed from " + org.Name})
}

// handleUserDelete removes an account entirely. Instance-wide, so super-admin
// only: an owner removes a membership, it does not delete a person.
func (s *server) handleUserDelete(w http.ResponseWriter, r *http.Request) {
	if !s.requireSuperadmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin user delete rejected", http.StatusForbidden)
		return
	}
	userID, err := strconv.ParseInt(r.FormValue("user"), 10, 64)
	if err != nil || userID <= 0 {
		s.failStatus(w, r, http.StatusBadRequest, "bad user id")
		return
	}
	if userID == accessScope(r).UserID {
		s.failStatus(w, r, http.StatusForbidden, "you cannot delete your own account")
		return
	}
	if err := s.st.DeleteUser(userID); err != nil {
		s.renderOrgs(w, r, map[string]any{"Error": err.Error()})
		return
	}
	_ = s.st.RecordAdminAction(s.actor(r), "user.delete", strconv.FormatInt(userID, 10), "completed")
	w.Header().Set("Cache-Control", "no-store")
	s.renderOrgs(w, r, map[string]any{"Flash": "Account deleted"})
}
