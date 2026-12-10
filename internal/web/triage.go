package web

import (
	"log"
	"net/http"
	"strconv"
	"strings"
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
	if err := s.st.SetIssueAssignee(id, userID); err != nil {
		s.fail(w, r, err)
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
	if err := s.st.RecordIssueAction(actorEmail(r), "issue.assign", id, detail); err != nil {
		log.Printf("audit issue.assign %d: %v", id, err)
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
