package web

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/iniznet/nightpost/internal/store"
)

// S6: issue accountability. Triage writes go to the existing admin_actions
// ledger, so "who closed it and why" has one home and no parallel table.

const maxIssueNote = 2000

// cleanNote strips NUL bytes and surrounding whitespace. A note is data, never
// markup: the template engine escapes it on render.
func cleanNote(raw string) string {
	return strings.TrimSpace(strings.ReplaceAll(raw, string([]byte{0}), ""))
}

// noteValue validates one note field. Empty is allowed only where the caller
// says so (resolve/reopen), never for a standalone note.
func noteValue(r *http.Request, required bool) (string, bool) {
	note := cleanNote(r.FormValue("note"))
	if required && note == "" {
		return "", false
	}
	if utf8.RuneCountInString(note) > maxIssueNote {
		return "", false
	}
	return note, true
}

// actorEmail is the audit identity. It is snapshotted into admin_actions, so a
// later user deletion cannot erase who did the work.
func actorEmail(r *http.Request) string {
	if sc := accessScope(r); sc != nil && sc.Email != "" {
		return sc.Email
	}
	return "operator"
}

func actionLabel(action string) string {
	switch action {
	case "issue.resolve":
		return "Resolved"
	case "issue.reopen":
		return "Reopened"
	case "issue.assign":
		return "Assigned"
	case "issue.note":
		return "Note"
	default:
		return action
	}
}

// issueForWrite resolves the issue and enforces write scope: 404 for an unknown
// or foreign issue, 403 for a viewer. It writes the failure itself.
func (s *server) issueForWrite(w http.ResponseWriter, r *http.Request) (*store.Issue, int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.failStatus(w, r, http.StatusBadRequest, "bad id")
		return nil, 0, false
	}
	issue, err := s.st.Issue(id)
	if err != nil {
		s.failStatus(w, r, http.StatusNotFound, "not found")
		return nil, 0, false
	}
	// A foreign issue is a 404, never a 403: the answer must not confirm that
	// another tenant's issue id exists.
	if !accessScope(r).canSeeProject(issue.ProjectKey) {
		http.NotFound(w, r)
		return nil, 0, false
	}
	if !s.requireProjectWrite(w, r, issue.ProjectKey) {
		return nil, 0, false
	}
	return issue, id, true
}

// handleIssueAssign wires the existing assignee column behind org-membership
// validation, then records who did it.
func (s *server) handleIssueAssign(w http.ResponseWriter, r *http.Request) {
	issue, id, ok := s.issueForWrite(w, r)
	if !ok {
		return
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("assignee_user_id")), 10, 64)
	if err != nil || userID < 0 {
		s.failStatus(w, r, http.StatusBadRequest, "bad assignee")
		return
	}
	orgID := s.st.OrgForProject(issue.ProjectKey)
	if !s.st.CanAssignToOrg(userID, orgID) {
		s.failStatus(w, r, http.StatusBadRequest, "that user does not belong to this organisation")
		return
	}
	detail := "unassigned"
	if userID > 0 {
		for _, a := range mustAssignees(s.st, orgID) {
			if a.ID == userID {
				detail = "assigned to " + a.Email
				break
			}
		}
	}
	// One transaction: a failed audit row must not leave an assignment nobody
	// can trace (iniznet/nightpost#31).
	if err := s.st.SetIssueAssigneeWithAudit(id, userID, actorEmail(r), detail); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/issues/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// handleIssueNote records a standalone plain-text note. It changes no state.
func (s *server) handleIssueNote(w http.ResponseWriter, r *http.Request) {
	_, id, ok := s.issueForWrite(w, r)
	if !ok {
		return
	}
	note, valid := noteValue(r, true)
	if !valid {
		s.failStatus(w, r, http.StatusBadRequest, "a note is required (1 to 2000 characters)")
		return
	}
	if err := s.st.RecordIssueAction(actorEmail(r), "issue.note", id, note); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/issues/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

func mustAssignees(st *store.Store, orgID int64) []store.Assignee {
	list, err := st.EligibleAssignees(orgID)
	if err != nil {
		return nil
	}
	return list
}

// ---------------------------------------------------------------------------
// R2-3: mute, merge and bulk. Each verb lands its state change and its audit row
// in ONE store transaction; the handler owns only the scope checks.
// ---------------------------------------------------------------------------

// ignorePresets are the mute windows the detail page offers.
var ignorePresets = []string{"1h", "24h", "7d"}

// handleIssueIgnore mutes one issue for a preset window and records why. "off"
// (and an absent preset) unmutes.
func (s *server) handleIssueIgnore(w http.ResponseWriter, r *http.Request) {
	_, id, ok := s.issueForWrite(w, r)
	if !ok {
		return
	}
	preset := strings.TrimSpace(r.FormValue("preset"))
	until, valid := store.IgnoreUntil(preset, time.Now())
	if !valid {
		s.failStatus(w, r, http.StatusBadRequest, "preset must be 1h, 24h, 7d or off")
		return
	}
	reason := cleanNote(r.FormValue("reason"))
	if utf8.RuneCountInString(reason) > maxIssueNote {
		s.failStatus(w, r, http.StatusBadRequest, "the reason is capped at 2000 characters")
		return
	}
	detail := "muted for " + preset
	if until == 0 {
		detail = "unmuted"
	}
	if reason != "" {
		detail += " — " + reason
	}
	if err := s.st.SetIssueIgnoredWithAudit(id, until, actorEmail(r), detail); err != nil {
		s.fail(w, r, err)
		return
	}
	http.Redirect(w, r, "/issues/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// handleIssueMerge folds the named duplicate into the issue in the path and
// records who did it. BOTH ends must be inside the caller's scope AND inside one
// org: a merge moves occurrences between issues, so it is a tenant boundary, not
// a UI action.
func (s *server) handleIssueMerge(w http.ResponseWriter, r *http.Request) {
	primary, id, ok := s.issueForWrite(w, r)
	if !ok {
		return
	}
	dupID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("duplicate_id")), 10, 64)
	if err != nil || dupID <= 0 {
		s.failStatus(w, r, http.StatusBadRequest, "a duplicate issue id is required")
		return
	}
	if dupID == id {
		s.failStatus(w, r, http.StatusBadRequest, "an issue cannot be merged into itself")
		return
	}
	dup, derr := s.st.Issue(dupID)
	if derr != nil {
		// Unknown and foreign answer the same 404, so a probe learns nothing.
		http.NotFound(w, r)
		return
	}
	sc := accessScope(r)
	if !sc.canSeeProject(dup.ProjectKey) {
		http.NotFound(w, r)
		return
	}
	if s.st.OrgForProject(dup.ProjectKey) != s.st.OrgForProject(primary.ProjectKey) {
		// Two orgs never merge, even for a super-admin: the occurrence move is a
		// tenant boundary.
		http.NotFound(w, r)
		return
	}
	if !s.requireProjectWrite(w, r, dup.ProjectKey) {
		return
	}
	detail := fmt.Sprintf("#%d merged into #%d", dupID, id)
	if err := s.st.MergeIssuesWithAudit(id, dupID, actorEmail(r), detail); err != nil {
		s.failStatus(w, r, http.StatusBadRequest, "that pair cannot be merged: "+err.Error())
		return
	}
	http.Redirect(w, r, "/issues/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// handleIssueUnmerge restores the duplicate in the path and records it.
func (s *server) handleIssueUnmerge(w http.ResponseWriter, r *http.Request) {
	_, id, ok := s.issueForWrite(w, r)
	if !ok {
		return
	}
	if err := s.st.UnmergeIssueWithAudit(id, actorEmail(r), "unmerged"); err != nil {
		s.failStatus(w, r, http.StatusBadRequest, err.Error())
		return
	}
	http.Redirect(w, r, "/issues/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
}

// bulkMaxIssues caps one submission: the bar is a triage shortcut, not a batch
// API.
const bulkMaxIssues = 100

// handleIssuesBulk applies one verb to the selected issues. EVERY id is resolved
// against the caller's scope BEFORE the first write, so one foreign id aborts
// the whole submission with a 404 and mutates nothing.
func (s *server) handleIssuesBulk(w http.ResponseWriter, r *http.Request) {
	// The body carries a repeated field, so it must be parsed before the ids are
	// read: r.FormValue would parse it one field too late.
	if err := r.ParseForm(); err != nil {
		s.failStatus(w, r, http.StatusBadRequest, "bad form body")
		return
	}
	sc := accessScope(r)
	if !sc.canWriteAny() {
		s.failStatus(w, r, http.StatusForbidden, "your role cannot triage issues")
		return
	}
	ids := make([]int64, 0, 16)
	for _, raw := range r.Form["issue_id"] {
		id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || id <= 0 {
			s.failStatus(w, r, http.StatusBadRequest, "bad issue id")
			return
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		s.failStatus(w, r, http.StatusBadRequest, "select at least one issue")
		return
	}
	if len(ids) > bulkMaxIssues {
		s.failStatus(w, r, http.StatusBadRequest, "select at most 100 issues")
		return
	}
	action := strings.TrimSpace(r.FormValue("action"))
	assignee := int64(0)
	switch action {
	case store.BulkResolve, store.BulkReopen, store.BulkIgnore24h:
	case store.BulkAssign:
		userID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("assignee_user_id")), 10, 64)
		if err != nil || userID < 0 {
			s.failStatus(w, r, http.StatusBadRequest, "bad assignee")
			return
		}
		assignee = userID
	default:
		s.failStatus(w, r, http.StatusBadRequest, "unknown bulk action")
		return
	}

	// Validation pass: resolve every id and prove the caller may write it. The
	// unique list is what the store sees, so a repeated checkbox is one write.
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	orgID := int64(0)
	for _, id := range ids {
		issue, err := s.st.Issue(id)
		if err != nil || !sc.canSeeProject(issue.ProjectKey) {
			// Unknown, foreign and archived answer the same 404 and change nothing.
			http.NotFound(w, r)
			return
		}
		if !sc.canWriteProject(issue.ProjectKey) {
			s.failStatus(w, r, http.StatusForbidden, "your role cannot change one of the selected issues")
			return
		}
		if orgID == 0 {
			orgID = s.st.OrgForProject(issue.ProjectKey)
		}
		if !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if action == store.BulkAssign && !s.st.CanAssignToOrg(assignee, orgID) {
		s.failStatus(w, r, http.StatusBadRequest, "that user does not belong to this organisation")
		return
	}
	if _, err := s.st.BulkTriage(action, unique, assignee, actorEmail(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	back := "/errors"
	if from := safeBack(r.FormValue("from")); from != "" {
		back = from
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}
