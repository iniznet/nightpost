# Roles

Who may see what, and where the check lives. Read this before adding a route.

## Shape

Two layers. `users.is_superadmin` is instance-wide. Every other account is bounded
by its `org_members` rows. A project belongs to one org (`projects.org_id`), so a
role on the org is a role on the project.

```mermaid
graph TD
  U["users<br/>is_superadmin"] -->|1| A{"instance admin?"}
  A -->|yes| ALL["every org, /settings, /orgs, /keys"]
  A -->|no| M["org_members<br/>owner | admin | viewer"]
  M --> O["one org"] --> P["its projects"] --> PAGE["telemetry pages"]
```

| Role | Reads | Writes |
|---|---|---|
| super-admin | every org, `/settings`, `/keys`, `/orgs`, every telemetry page | everything: org create/delete, project assign, purge/delete, members, accounts |
| `owner` | its orgs | triage, its orgs' keys and CORS, members inside its own orgs |
| `admin` | its orgs | triage, its orgs' keys and CORS; no `/orgs`, no `/settings` |
| `viewer` | its orgs, read-only | nothing: every POST answers 403 |

## Invariants

- The scope is resolved once, in `Auth.Gate` (`internal/web/auth.go`), and carried on
  the request context as `AccessScope` (`internal/web/scope.go`). Never from a form
  field or a cookie field the caller can edit.
- A foreign org or project answers **404**, never 403: a 403 confirms the object
  exists. The denial is a bare `http.NotFound`, not the rendered shell, because the
  shell echoes the request URI back into the body.
- A naked-id page resolves the record's own project before rendering: issue,
  profile, trace, route and job each check the row, never the filter bar.
- A trace is visible only when every leg is in scope.
- An omitted `?org=` resolves to the caller's first assigned org, never to
  `DefaultOrgID`.
- Hiding a control in a template is a courtesy. The handler re-checks.

## Revocation

`org_members` changes and account deletion push `users.sessions_valid_after`
forward, so the stateless `frmon_session` cookie dies on the next request rather
than at expiry. A deleted account resolves to no user, which the gate treats as no
session.

## The upgrade rule

Every account that predates `users.is_superadmin` is promoted exactly once, guarded
by the `tenancy_superadmin_migrated` settings sentinel. `SeedMemberships` seeds only
super-admins into the default org: without that `WHERE`, a client viewer would
become an owner of `DefaultOrgID` on every restart.

## Failure modes

| Symptom | Cause | Fix |
|---|---|---|
| every page 404 for a signed-in client | the account holds no membership, or a membership was removed | re-add it at `/orgs` |
| a client sees another tenant's project | a list query was called without the scoped project, or a new route skipped `scopedToolbar` | check the handler, then add the case to `internal/web/tenancy_test.go` |
| a downgraded user keeps writing | the change bypassed `UpdateOrgMemberRole` | call the store helper, never raw SQL |

## Operations

Add a member at **Configure ▸ Organisations**: email, initial password, org, role.
Every accepted change writes an `admin_actions` line (`org.member.create`,
`org.member.role`, `org.member.remove`, `user.delete`). Delete an account only from a
super-admin session, and only while another super-admin remains.
