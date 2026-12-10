# PRODUCT.md
> Inferred from the explicit brief and repo code (no interview was conducted);
> assumptions are labeled. Correct anything wrong and this file becomes the
> product context of record.
## What this is
nightpost is the first-party observability sink for the Fenrir Realm
platform (): one static Go binary ingesting
exceptions, logs and performance profiles from every first-party stack — Laravel
11 backend (PHP), SvelteKit reader frontend and SvelteKit admin panel
(JavaScript/TypeScript), plus the Drive sync worker (Python) via its
Sentry-compatible DSN path if ever needed.
The M6 program () productizes this service into
**Nightpost** (nightpost.dev) — a self-hosted, one-binary observability product
for PHP + JS stacks. (IA consolidation) is the UX foundation and must land
before any fork.
## Who uses it
The operator's developers, on-call or investigating after a deploy. Sessions
are short and goal-directed: "something is slow/broken right now — which
defect, where, since when".
## Product success
- An on-call developer identifies the current top defect and its last
  occurrence in under 10 seconds from the dashboard.
- A stack trace on the detail page names the failing frame for BOTH stack
  flavors we store: PHP (Sentry frames) and JavaScript (first-party reports).
- Performance regressions surface as route latency (request profiles) and
  function self-time (callgraph hotspots) without opening a spreadsheet.
- The sink survives production volume: bounded retention, no unbounded
  growth, ingest never blocked by UI work.
- A reader asking "why is my data missing?" gets an answer from the page
  footer, not from a support thread.
## Surface map (Operate mode)
Six destinations — **Now · Errors · Performance · Releases · Jobs · Configure**. Every page carries the
same sticky bar: destinations on line one, scope on line two. Scope is stated in
words under the page title ("backend · 24h · production"), and every filter form
carries the full scope through one shared partial, so a page filter can never
widen or narrow the tenant scope silently.
**Errors** — `/errors`
- *Exceptions* (default): exception-class defect list, filters, trend
  sparklines, keyset pagination, per-fingerprint detail at `/issues/{id}`.
  Only an exception carries a resolve state; log-type pseudo-issues stay out of
  this stream. A writer also gets one checkbox per row and one bar to resolve,
  reopen, ignore for 24 h or assign the whole selection in a single transaction;
  a viewer gets no form. The detail page mutes for 1 h / 24 h / 7 d (or unmutes)
  and folds a duplicate in, each with its own audit row. Search reads an FTS5
  index over title, class, fingerprint and channel, so a class name finds its
  defects without a table scan.
- *Logs*: the Monolog stream (type=log) with level / channel / env filters and
  a 15 s refresh, cross-linked with Exceptions. Read-only: a log group is an
  event stream, so it renders no Resolve control and the resolve endpoint
  refuses it.

The split follows the **producer**, not the severity. An exception at `warning`
is a defect — ranked by pain, resolvable. A log record at `warning` is an event
— chronological, read-only. Both tabs build their level facet from the rows they
can actually show, so a producer's own vocabulary (`notice`, `critical`,
`deprecated`) is never truncated to a hardcoded set.
**Performance** — `/performance`
- *Endpoints* (default): request profiles aggregated by route (count · p50 ·
  p95 · total · avg · max), each route drilling into the raw samples behind it
  and from there into a cross-service trace.
- *Traces*: one row per cross-service request — legs, total window, a
  has-tree badge for the call-tree drill-down, and the depth-cap note.
- *Hotspots*: self-time leaderboard over recent callgraphs, with an
  app-vs-framework scope filter, proportional bars, a real file column and
  pagination.
**Now** — `/` opens with a ranked **Top defects right now** block across every
project in scope (project · defect · level · count · trend · last seen), then the
per-project strip, then the aggregates. Each aggregate table carries a Project
column, so an all-projects row is attributable. The triage card that answers
"new since release / p95 delta" survives on the single-project view. · `/queries` slow statements · `/jobs` queue/command
health · `/orgs` organizations (create an org, move projects under it) ·
`/keys` ingest keys · `/alerts` alerts · `/digest` weekly digest · `/settings` settings.
History: the pre-paths (`/issues`, `/logs`, `/profiles`, `/slowest`,
`/traces`, `/traces/{id}`) keep serving the same content (Expand/Contract).
## Settings
Operator-tunable values live in the **database**, edited at `/settings`: the
retention window, the prune interval, the per-fingerprint occurrence cap, the
profiles kept per project, and the ingest rate/burst. The process flags are
**import-once defaults** — a key is seeded only when absent, so a value saved
in the UI wins from then on, across restarts and redeploys. The retention loop
re-reads its knobs every cycle, and the shaper re-reads the rate/burst rows
every ten seconds, so every key is *live* and a saved value applies without a restart.

## Weekly digest
Each org can email a weekly health digest: errors beside last week, open and new
issues, missed jobs, releases, the slowest journeys. `/digest` renders the same
report as a printable page a viewer may open. One send per ISO week, ever
([digest.md](docs/digest.md)).
## Tenancy
An **org** groups projects through an additive `projects.org_id`; an unassigned
project belongs to `Default`. Assignment never touches a project's key, so no
producer is reconfigured to become tenanted, and budgets stay per project.

**The org hierarchy is an authentication boundary.** `users.is_superadmin` marks an
instance-wide account, promoted once for pre-existing accounts (sentinel
`tenancy_superadmin_migrated`). An org role then decides everything else: a foreign
org or project answers 404, every viewer POST answers 403, a role change revokes the
cookie, and the last super-admin cannot be deleted. Matrix: DESIGN.md §Roles.
## Scale: the single-node ceiling
Every ingest write serializes through ONE SQLite WAL writer, so "how many apps
can one binary take?" has a measurable answer rather than a vibe. Measured on
this repo's benchmark dataset (20,620 issues, 196,500 occurrences, 60,000
profiles, ~24 MB on disk):
| Operation | Measured |
|---|---|
| Ingest writes (profiles) | **6,500-9,500 events/s** (2,000 writes in 219-305ms) |
| `Issues` (errors, newest 50) | 5ms |
| `Issues` (logs, newest 50) | 28ms |
| `IssueTotal` / `LogLevels` | 3.5ms / 9ms |
| `HourBuckets` (24h, the slowest) | 132ms |
| `Profiles` (newest 50) | 0.5ms |
| `Traces` (24h) | 6ms |
| Full retention cycle | ~2.9s |
Reproduce with `MONITOR_SCALE=1 go test ./internal/store/ -run TestScaleLatency -v`
(env-gated so CI never pays for it; `MONITOR_SCALE_DB=<path>` writes a real file
so you can point a server at the same data).
The number to plan with is the **write** ceiling: roughly one order of magnitude
below 10k events/s, and more cores do not help because there is one writer. That
is the honest limit of the one-file design and far above a mid-size app (500
req/s sampling 5% is ~25 events/s); past it, run more instances with different
projects, not a bigger one.
**Hourly rollups were considered and NOT built**: the dashboard is fine (one
query over 100ms, the rest under 30ms), so the read was fixed instead by driving
from `issues` through its existing covering index (213ms -> 132ms); a new index
that traded 31% of ingest throughput was measured and rejected.
## Retention, and what bounds the `issues` table
Retention bounds raw volume by age and by per-issue cap, and now also bounds the
issue table itself:
- **Occurrences** are deleted past the retention window, and capped per issue so
  one high-frequency fingerprint cannot flood the table.
- **Profiles** keep a per-project window, so one noisy project cannot evict
  another's profiles.
- **Issues are archived, never deleted.** The defect list is history, so a row
  whose occurrences retention has already removed, and which has not been seen
  since, is marked archived: it leaves the live lists and counts, but its count
  and first-seen date survive. This exists because every distinct log message is
  an `issues` row — a chatty app produced 20,000 of them in a single day of real
  volume — so without it the table grows for the life of the install.
- **An archived issue that RECURS is un-archived** by the next occurrence of the
  same fingerprint. A one-way archive would hide a returning defect forever,
  which is worse than an unbounded table.
- **Archiving never removes a project.** Project discovery reads issues without
  the archive guard on purpose, so a project whose issues are all archived stays
  listable at `/keys` — otherwise archiving could lock an operator out of
  rotating its key.
## Install posture
Three things a self-hosted install must get right by default, because getting
them wrong is silent rather than loud:
- **The dashboard session key survives restarts.** Point
  `-session-secret-file` at a mounted path and the generated key is persisted
  there (0600). Without it the key is random per boot and every deploy logs the
  admins out.
- **A recovered password is never written to a log.** `-reset-admin` writes it
  to a 0600 file and names that path; container stdout lands in the json-file
  log, which would keep the credential for the log's whole rotation window.
- **The browser allowlist is per project.** A tenant's front end is a different
  origin, so the allowlist lives on the project row (edit it at `/keys`) and
  `-cors-origin` is only the seed for a row that is empty. A wildcard is
  refused: these routes accept unauthenticated browser posts.
### Health contract
Two endpoints, two different jobs — pointing a check at the wrong one is the
usual way this goes wrong:
| Endpoint | Kind | Checks | Answers |
|---|---|---|---|
| `GET /up` | liveness | nothing but "the process answers" | always `200` |
| `GET /ready` | readiness | a real database query | `200 {"status":"ok","db":"ok","revision":"…"}` or `503` with the error |
`/up` never touches the database on purpose: a container whose database is
briefly unavailable should not be killed and restarted into the same problem.
Gate traffic on `/ready`; restart on `/up`.
### Joining traces without a Nightpost client
Point any OpenTelemetry-instrumented service at an ingest route and propagate
the W3C `traceparent` header — no SDK, no payload field. Precedence is the
payload's own `trace_id`, then `X-Monitor-Trace-Id`, then `traceparent`. A
malformed `traceparent` is ignored rather than guessed at, so it can never
group unrelated requests under one key.
## Ingress posture
Ingest is safe behind the docker network, but it is hardened for public
ingress because one property cannot be relied on forever: the `{project}` path
segment is chosen by the caller. Three ceilings make a distinct-name flood
pointless — a **global** ceiling across all projects, a **per-source-address**
ceiling, and a **bounded** auto-provision budget (past `-max-auto-projects` a
new unsigned name is refused instead of minting a project row).
`-require-ingest-keys` turns unsigned ingest off entirely for a deployment
exposed through a reverse proxy. `X-Forwarded-For` is deliberately not
trusted, so behind a proxy the operator sets `-ingress-ip-rate 0` and the
global ceiling does the work. The footer strip counts every leg.
## Access posture
The dashboard is auth-gated by an HMAC session cookie with first-run `/setup`
that closes permanently once the first admin exists; `/up` and the ingest
routes stay unauthenticated-by-design and are gated by per-project ingest keys.
Multi-tenancy (org → project hierarchy) and public-ingress hardening
(per-project CORS, auto-provision throttling) are part of this server. Never serve the dashboard
over plain HTTP at a public ingress without TLS. Read-only client shares live at `/share/{token}`;
scope, revocation and the excluded surfaces are in [docs/share-links.md](docs/share-links.md). A project is created and verified at `/keys`; the states are in [docs/onboarding.md](docs/onboarding.md). Issue ownership, the audit timeline and the share-link visibility rule are in [docs/triage.md](docs/triage.md). What storage keeps and what it drops is in [docs/retention.md](docs/retention.md).
## Out of scope (deliberate)
- No APM rewrite, no external SaaS dependencies.
- No runtime JavaScript in the UI (server-rendered HTML + inline CSS only).
- Producers (backend/front/admin) are documented in their own repos; this
  service only owns the wire contracts it serves.
