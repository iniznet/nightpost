# Share links

A share link is a **capability URL**: `/share/{token}` serves a read-only slice of
one org to someone with no account. The token is the whole credential. There is
no session, no cookie, and no way to widen the scope from the URL.

## Request path

```mermaid
sequenceDiagram
    participant C as Client
    participant W as /share middleware
    participant S as SQLite
    C->>W: GET /share/{token}/issues
    W->>S: SELECT by sha256(token)
    S-->>W: org, project, expiry, revoked
    W->>W: build read-only scope as viewer
    W->>C: 200 with no-store, no-referrer, noindex
```

## What a client can see

| Path | View |
| --- | --- |
| `/share/{token}` | overview: health, open issues, slow journeys, missed jobs, recent releases |
| `/share/{token}/issues` | issue list |
| `/share/{token}/issues/{id}` | issue detail, no resolve or reopen |
| `/share/{token}/performance` | journeys |
| `/share/{token}/performance/routes` | route list |
| `/share/{token}/performance/routes/{id}` | route detail |
| `/share/{token}/performance/requests/{trace}` | one trace |
| `/share/{token}/jobs` | job list |
| `/share/{token}/jobs/{kind}/{name}` | one job |
| `/share/{token}/releases` | releases |
| `/share/{token}/digest` | the printable 7-day digest |

Each view is the same handler a signed-in user hits. The difference is the scope
the middleware builds, so the tenancy guards are the ones already tested.

## Security model

- **Token.** 32 bytes from `crypto/rand`, base64url, 43 characters. The store
  keeps `hex(sha256(token))` and nothing else. A database dump cannot mint a
  working URL, and the management page never renders one again.
- **Lookup.** Hash the path segment, find the row, compare the stored hash in
  constant time, then refuse anything revoked or expired. Every refusal is
  **404**, so a probe cannot tell "wrong token" from "another tenant's id".
- **Scope.** Built server-side from the row: one org, the link's projects (or all
  of them), role `viewer`, and a share flag. A request cannot name an org or a
  project outside it: `?org=` and `?project=` resolve through the same guard a
  signed-in account uses, which answers 404.
- **No session.** `/share/` is mounted before `auth.Gate` and creates no cookie.
  Nothing about the request becomes a login.
- **Writes.** Any method other than `GET`/`HEAD` under `/share/` answers **405**.
  The allowlist has no mutating route to reach.
- **Excluded surfaces.** `/logs`, `/keys`, `/orgs`, `/settings` and `/alerts`
  answer 404. Raw Monolog is excluded on purpose: a log line can carry a
  password, a token or customer prose, and a share link is meant for a client
  stakeholder, not for a security review.
- **Headers.** Every response sets `Cache-Control: no-store`,
  `Referrer-Policy: no-referrer` and `X-Robots-Tag: noindex, nofollow`. A
  capability URL that lands in a cache, a referrer header or an index is a leak.

## Lifecycle

1. **Create.** Configure > Organisations > Client share links. A label, an
   optional project, and an expiry of 7, 30, 90 days or never.
2. **Show once.** The full URL is rendered in the create response. It is never
   stored in the page, never in a `Location` header, never in the audit log, and
   never on a later `GET /orgs`. If it is lost, revoke and mint another.
3. **Use.** `last_used_at` is written at most once every five minutes, so reads
   stay on the read connection and never queue behind the single SQLite writer.
4. **Revoke.** Instant: the next request hashes to a row that says revoked and
   answers 404.

The audit log records `share.create` and `share.revoke` with the link id, label
and scope — never the token or its hash.

## Scope rules

- An **org link** reaches every project the org owns. A project that joins the
  org later is reachable too, because the scope is resolved per request.
- A **project link** reaches exactly one project. A sibling project's ids,
  filters and lists answer 404.
- If the project leaves the org, the link stops resolving: the middleware answers
  404 rather than serving a project the org no longer owns.
- The view resolves one project at a time, exactly like a signed-in viewer, with
  a selector. That keeps every existing query tenancy-safe.

## Operations

- Set `alerts_base_url` when the instance is behind a proxy: the share URL in the
  create response is built from it, so the client receives a link that resolves
  from where they are.
- Revocation needs no deploy and no cache purge: nothing is cached.
- A share link costs one indexed lookup and one debounced update per view. It
  adds no background work.

## Failure modes

| Symptom | Meaning |
| --- | --- |
| 404 on every path | token unknown, revoked, expired, or its project left the org |
| 405 | a form or client tried to write through a share link |
| 404 on one id | that id belongs to another org or project |
| empty project list | the org has no projects yet |
