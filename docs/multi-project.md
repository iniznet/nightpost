# Multi-project scope

What this is: how a signed-in caller's project scope is resolved, and why an org
with no projects is answered before a query runs. Read it when you add a screen,
a store query, or change project selection (#33).

## Shape

One resolver owns the decision. Every page enters through `scopeToolbar`
(`internal/web/scope.go`), whether it calls it directly or via
`scopedToolbar` / `scopedPerf`, so a new screen inherits the boundaries below
without writing a check.

```mermaid
graph TD
  A[?project=] --> B{caller unrestricted?}
  B -->|superadmin| C[keep as sent: empty means instance-wide]
  B -->|scoped| D[resolve org from ?org= or first org]
  D --> E{org owns projects?}
  E -->|0| F[render 200 'No projects yet'<br/>zero SQL]
  E -->|1..N| G{value is '', 'all' or an owned key?}
  G -->|owned key| H[Project = key]
  G -->|'', 'all'| I[Project = first key]
  G -->|foreign key| J[404]
```

## Invariants

- **Empty project never reaches a query.** The legacy store queries spell
  `(? = '' OR project_key = ?)`, so an empty value means *every tenant*. An org
  with no projects is answered at the resolver, not in the store.
- **The seal covers telemetry, not configuration.** A brand-new org owns no
  projects, and creating the first one happens on a configure page, so
  `/orgs`, `/keys`, `/alerts` and `/digest` opt into `scopedConfigure` and
  reach the org with `Project` empty (#44). Every telemetry page keeps the
  sealed empty state. The opt-in is per handler, so a telemetry screen cannot
  inherit it by accident; each configure page still filters its own lists
  through `projectScope(t)` or `canSeeProject`, so an empty project string
  there yields zero rows, never every tenant.
- **A foreign key answers 404, not 403.** A probe must not learn whether another
  org's project exists. Both `canSeeProject` and this resolver follow that rule.
- **Single-project orgs are byte-identical to before.** `?project=` still
  resolves to their one key, and the merged helpers call today's exact store
  function when the set holds one key; no golden page moves.
- **A project set fails closed.** `projectInClause` compiles an empty set to
  `1 = 0`, so a caller that loses its keys reads nothing rather than everything.
- **`all` is an alias for the empty value.** The selector's empty option is the
  native spelling; `?project=all` is accepted so a hand-written link works.
- **Unrestricted callers keep today's meaning.** For a superadmin an empty
  project still means instance-wide, because that is a deliberate view, not a
  leaked default.
- **A merged percentile is recomputed, never merged.** `RequestStatsForProjects`
  and `RequestP95DeltaForProjects` read every sample in the set and take the
  percentile once, through the store's one index rule (`percentileOf`,
  `percentile95`). Averaging, or taking the worst of, two per-project p95s
  reports a request no client made.
- **A set read never calls a legacy unfiltered reader.** `Services("")` means
  every tenant, so a set page fans out one project at a time.
- **A row badge is opt-in by `AllProjects`.** A set page names the project on
  every row; a single-project org and an unrestricted caller render the markup
  they rendered before, which is what keeps the goldens still.
- **`Orphaned` is a warning, not a grant.** A project-scoped link whose project
  left its org reads `Orphaned` on `/orgs` and stays revocable, and the share
  middleware still refuses it at use. The label never widens the scope.

## Current state (part of #33)

A screen opts into the project set by calling `scopedToolbarMulti` instead of
`scopedToolbar`; every other screen keeps the single-project path, because a
query that receives an empty project reads every tenant. Each screen gains the
set in its own change with its own guard:

| Slice | Screens | Store work |
|---|---|---|
| 2a-1 | none — resolver only | zero-project seal, `all` alias, 404 |
| 2a-4 **done** | `/queries`, `/jobs`, `/releases` | three set leaderboards; `projectFilter()` returns the bound set, never `nil` |
| 2a-3 **done** | `/` Now and the `/share/{token}` landing | summary strip filtered to the set, `QueryLeaderboardForProjects`, `JobLeaderboardForProjects`, `ReleasesWithHealthForProjects` |
| 2a-2 **done** | `/errors`, `/issues`, `/logs` | `IssueQuery.Projects` (one keyset over `project_key IN (?,…)`), `LevelsForProjects`, `LogLevelsForProjects`, `IssueSparklinesForProjects`, `LatestReleaseForProjects` |
| 2a-5 **done** | `/performance`, `/performance/routes` | `JourneysForProjects` (one read), `RouteIndexForProjects` (fan-out), `RequestStatsForProjects` and `RequestP95DeltaForProjects` (merged samples); the routes page gains an org-wide latency strip that a single-project org does not render |
| 2b **done** | row badges on `/errors`, `/issues`, `/releases`, `/jobs`, `/queries`, `/performance/routes`; `/orgs` orphaned share status | none — the toolbar's `AllProjects` and `ProjectsInOrg` already answer it |

## Failure modes

| Symptom | Cause | Answer |
|---|---|---|
| A page shows rows with no project chip | a new handler skipped `scopedToolbar` | add the guard test row and use the resolver |
| A merged list shows only the first project | handler still calls `scopedToolbar` | switch it to `scopedToolbarMulti` |
| A project card names a project the caller does not own | the strip was not filtered by set membership | filter `DashboardSummaries` against `t.Projects` |
| `/errors` repeats a row on page 2 | the cursor was built per project instead of over the set | bind `IssueQuery.Projects` once |
| An org sees nothing but owns a project | key missing from `projectsByOrg` | check `AssignProjectToOrg` |
| `?project=all` shows one project | the handler still calls `scopedPerf` or `scopedToolbar` | switch it to the set resolver, then bind `projectFilter()` |
| A merged p95 names a request nobody made | two per-project percentiles were averaged | recompute from the merged sample |
| The performance service dropdown names a foreign service | the page called `Services("")` | fan out over `projectFilter()` |
| A multi-service list cannot say which project a row is from | the row template has no badge | add it inside the row's own cell, gated on `Toolbar.AllProjects` |
| A share link points at a project that moved away | the link outlived its project's org | `/orgs` names it `Orphaned`; revoke it |
| A list row gains a column only on a set page | the badge was written as its own `<td>` | put it inside an existing cell: a row must match its header |
| A zero-project org gets 500 | resolver bypassed on that route | route it through `scopeToolbar` |
| A zero-project org cannot create its first project | the configure page used `scopedToolbar` | use `scopedConfigure` (configure pages only) |
| A telemetry page renders for a zero-project org | its handler calls `scopedConfigure` | configure pages only; telemetry keeps `scopeToolbar` and `scopedToolbarMulti` |

## Operations

```sh
go test ./internal/web -run 'TestZeroProjectOrgSeesNothing|TestForeignProjectKeyIsNotFound|TestMultiProjectPerformance'
go test ./internal/web -run TestGoldenPerformancePages
```

Both guards are red if the resolver stops sealing: the first leaks another org's
error message, the second answers 200 where a 404 belongs. The third set is red
when a set read collapses to one project or loses its filter, and the golden run
is red the moment a single-project org's HTML moves.
