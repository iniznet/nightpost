package web

import "net/http"

// noProjectsDocument is the whole page a scoped caller sees when their org owns
// no projects. It is deliberately self-contained: rendering it must not touch a
// store query, because the legacy queries read an empty project as "every
// tenant" and this page exists to keep that state unreachable (#33).
const noProjectsDocument = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>No projects yet · Nightpost</title>
<style>body{font:16px/1.5 system-ui,sans-serif;margin:0;padding:3rem 1.5rem;color:#111}h1{font-size:1.25rem;margin:0 0 .5rem}p{margin:0;color:#555;max-width:44rem}</style>
</head><body><main><h1>No projects yet</h1>
<p>This organisation owns no projects, so there is nothing to show. Ask an operator to assign one.</p>
</main></body></html>
`

// renderNoProjects answers 200 with the empty state for an org that owns no
// projects. Every page reaches it through scopeToolbar, so one call seals the
// unfiltered window the legacy store queries would otherwise open.
func (s *server) renderNoProjects(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(noProjectsDocument))
}
