# Issue accountability

Who owns an issue, who closed it, and why. Configured on `/issues/{id}`; the record lives in the
existing `admin_actions` ledger, so there is no second audit table to keep in sync.

## Shape

```mermaid
graph LR
  A[issue page] -->|assign| B[issues.assignee_user_id]
  A -->|resolve or reopen| C[issues.resolved]
  A -->|mute| G[issues.ignored_until]
  A -->|merge or unmerge| H[issues.merged_into]
  A -->|note| D[admin_actions target=issue:id]
  C --> D
  B --> D
  G --> D
  H --> D
  D --> E[timeline]
  D --> F[weekly digest: resolved this week]
  L[/errors list] -->|bulk: resolve, reopen, ignore, assign| D
```

## Muting

- `POST /issues/{id}/ignore` takes `preset` = `1h`, `24h`, `7d` or `off`, plus an
  optional reason (≤ 2000 characters). The stamp and the `issue.ignore` row commit in one
  transaction (`SetIssueIgnoredWithAudit`).
- A mute is a READ filter. Ingest keeps counting: a muted defect that keeps firing is visible
  again the moment the window lapses, with its count intact.
- `off` unmutes; an unrecognised preset answers `400` rather than silently unmuting.

## Merging

- `POST /issues/{id}/merge` takes `duplicate_id` and folds that issue into the one in the
  path. Occurrences move, the primary's window widens, the duplicate keeps a pointer and is
  collapsed out of every list.
- **BOTH ends must sit in the caller's scope AND in one org.** A cross-org pair answers `404`
  and mutates nothing: the occurrence move is a tenant boundary, not a UI convenience.
- The store still refuses a pair from two different projects, so a merge inside a multi-service
  org needs the issues to share a project.
- `POST /issues/{id}/unmerge` clears the pointer and records `issue.unmerge`. The occurrences
  that moved stay with the primary: they cannot be told apart afterwards, and a wrong split would
  corrupt both windows.

## Bulk triage

- `/errors` renders a checkbox per row and one bar (resolve, reopen, ignore 24h, assign) inside
  a single form. A `viewer` — and every share request — renders no form at all.
- `POST /issues/bulk` **resolves every submitted id before the first write.** One unknown or
  foreign id answers `404` and changes zero rows, so a mixed selection cannot half-apply.
- The whole submission is one transaction with one `admin_actions` row per issue
  (`BulkTriage`). A repeat checkbox is deduplicated, and the cap is 100 ids.

## Wire context

- `/issues/{id}` renders the context the producer sent: `tags`, `runtime`, the `user` block
  (with the JS `user_id`), up to 25 breadcrumbs, sanitized `request.headers` and `extra`.
- **Sensitive keys are `[redacted]` everywhere**, at any depth: `authorization`, `cookie`,
  `set-cookie`, `x-api-key`, `x-monitor-key`, `token`, `secret`, `password`, `passwd`,
  `api_key`, `apikey`, `session`. The raw payload dump is redacted through the same function.
- `/share/{token}/issues/{id}` keeps `tags` and `runtime` and drops everything else: no
  `user`, no headers, no `extra`, and no raw dump to put them back.

## Search

- `issues_fts` is an external-content FTS5 table over `title`, `exception_class`,
  `fingerprint` and `channel`; the index is rebuilt at boot.
- It syncs on `INSERT` and on `UPDATE OF title, exception_class, channel` only. Occurrence
  ingest bumps `count` and `last_seen_at`, so it writes nothing to the index —
  `TestScaleLatency` is the gate.
- A search is tokenised and quoted, then run as prefix queries, so `:`, `"`, `*`, `-`, `(`
  and a bare `OR` are text instead of syntax. A query with no letters or digits falls back to
  the LIKE branch rather than erroring.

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
| `400` on mute | The preset is not `1h`, `24h`, `7d` or `off` | Pick one from the form |
| A muted issue is still on the list | `?status=all` or the window lapsed | Check `ignored_until`; a mute is a read filter |
| `404` on merge | One of the two issues is outside the caller's org | Both ends must be in one org |
| `400` on merge | The two issues belong to different projects | Merge inside one project |
| A bulk submission changed nothing | One id was foreign, so the whole batch aborted | Re-select; the answer is `404`, never a partial write |
| `[redacted]` where a header should be | The key is in the sensitive set | Working as designed |
| Search finds nothing for an exact phrase | Tokens are prefix-matched, not phrase-matched | Search a word, not a sentence |

## Operations

- "Resolved this week" in the weekly digest lists up to five issues closed in the trailing seven
  days, each with its latest `issue.resolve` note truncated to 140 characters.
- The digest reads only the org's own projects, so a shared or super-admin digest cannot carry
  another tenant's title.
