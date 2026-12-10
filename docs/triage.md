# Issue accountability

Who owns an issue, who closed it, and why. Configured on `/issues/{id}`; the record lives in the
existing `admin_actions` ledger, so there is no second audit table to keep in sync.

## Shape

```mermaid
graph LR
  A[issue page] -->|assign| B[issues.assignee_user_id]
  A -->|resolve or reopen| C[issues.resolved]
  A -->|note| D[admin_actions target=issue:id]
  C --> D
  B --> D
  D --> E[timeline]
  D --> F[weekly digest: resolved this week]
```

## Assignee rules

- Only a member of the issue's org, or a super-admin, may be assigned. Any other user is refused
  `400` and the column is unchanged. `0` means unassign and is always allowed.
- The picker is built from `EligibleAssignees(orgID)`, so another org's users never appear in
  the HTML.
- Triage is a write: an org `owner`/`admin` or a super-admin may assign, note, resolve or
  reopen. A `viewer` may read and may not post.
- A foreign issue answers `404`, never `403`: the response must not confirm that another
  tenant's issue id exists.

## The timeline

- Every triage write records `actor` (the caller's email snapshot), `action`
  (`issue.assign`, `issue.note`, `issue.resolve`, `issue.reopen`), `target = issue:<id>` and
  a plain-text `detail`.
- Notes are plain text, NUL-stripped, 1 to 2000 characters. The template escapes them; markup is
  never rendered.
- **The audit write is part of the state change, not a follow-up.** Resolve, reopen and assign
  write the issue row and the `admin_actions` row in ONE SQLite transaction
  (`SetResolvedWithAudit`, `SetIssueAssigneeWithAudit`). If the ledger insert fails, the request
  answers `500` and the state change rolls back: there is never a closed issue with no record of
  who closed it (iniznet/nightpost#31).
- A standalone note has no state change to pair with, so it is one insert; a failed note is a
  failed request.

## Visibility boundary

| Surface | Assignee | Actor emails | Notes |
|---|---|---|---|
| `/issues/{id}` as owner/admin | yes + picker | yes | yes + write form |
| `/issues/{id}` as viewer | yes | yes | yes, read-only, no forms |
| `/share/{token}/issues/{id}` | no | **no** | **no** — action and timestamp only |
| `/share/{token}/digest` | no | no | no resolution note |

A share link is anonymous: it may say an issue was resolved and when, never who did it or what
they wrote. The digest follows the same rule.

## Failure modes

| Symptom | Cause | Response |
|---|---|---|
| `400` on assign | The user belongs to another org | Pick an org member |
| `400` on note | Empty, or over 2000 characters | Shorten it |
| `403` on triage | The caller is a `viewer` | Ask an owner or admin |
| `404` on triage | The issue is outside the caller's org | No existence is confirmed across tenants |
| `500` on resolve/assign | The audit insert failed, so the transaction rolled back | Nothing changed; retry once the database is writable |

## Operations

- "Resolved this week" in the weekly digest lists up to five issues closed in the trailing seven
  days, each with its latest `issue.resolve` note truncated to 140 characters.
- The digest reads only the org's own projects, so a shared or super-admin digest cannot carry
  another tenant's title.
