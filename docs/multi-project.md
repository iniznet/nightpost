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
- **A foreign key answers 404, not 403.** A probe must not learn whether another
  org's project exists. Both `canSeeProject` and this resolver follow that rule.
- **Single-project orgs are byte-identical to before.** `?project=` still
  resolves to their one key; no golden page moves.
- **`all` is an alias for the empty value.** The selector's empty option is the
  native spelling; `?project=all` is accepted so a hand-written link works.
- **Unrestricted callers keep today's meaning.** For a superadmin an empty
  project still means instance-wide, because that is a deliberate view, not a
  leaked default.

## Current state (part of #33)

Multi-project orgs still resolve to their first project on every screen;
`AllProjects` is not enabled yet. Each screen gains it in its own change, with
its own guard, because the consumer set is wide (17 store queries across 8
handlers) and a partial migration would leave one screen unfiltered:

| Slice | Screens | Store work |
|---|---|---|
| 2a-1 (this one) | none — resolver only | zero-project seal, `all` alias, 404 |
| 2a-2 | `/errors`, `/issues`, `/logs` | `IssueQuery.Projects` (keyset) |
| 2a-3 | `/` | dashboard summaries + four leaderboards |
| 2a-4 | `/queries`, `/jobs`, `/releases` | leaderboards via `projectFilter()` |
| 2a-5 | `/performance`, `/performance/routes` | `RouteIndex`, journeys, percentiles |
| 2b | row badges, `/orgs` orphaned share status | none |

## Failure modes

| Symptom | Cause | Answer |
|---|---|---|
| A page shows rows with no project chip | a new handler skipped `scopedToolbar` | add the guard test row and use the resolver |
| An org sees nothing but owns a project | key missing from `projectsByOrg` | check `AssignProjectToOrg` |
| `?project=all` shows one project | expected until that screen's slice lands | see the table above |
| A zero-project org gets 500 | resolver bypassed on that route | route it through `scopeToolbar` |

## Operations

```sh
go test ./internal/web -run 'TestZeroProjectOrgSeesNothing|TestForeignProjectKeyIsNotFound'
```

Both guards are red if the resolver stops sealing: the first leaks another org's
error message, the second answers 200 where a 404 belongs.
