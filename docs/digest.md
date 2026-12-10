# Weekly digest

One email per enabled org per ISO week, and the same report as a printable page.

## Shape

```mermaid
graph LR
  T["dispatcher tick"] --> D{"due?<br/>weekday+hour UTC"}
  D -->|yes| C["ClaimDigestRun<br/>(org, ISO week)"]
  C -->|claimed| B["BuildWeeklyDigest"]
  B --> R["RenderDigest<br/>plain + html"]
  R --> S["SendMultipart<br/>10s deadline"]
  S -->|ok| SENT["digest_runs.sent<br/>alerts_log: sent"]
  S -->|error| FAIL["digest_runs.failed<br/>alerts_log: failed"]
  FAIL -->|attempt < 3| C
```

| Table | Holds |
|---|---|
| `org_digest_settings` | one row per org: `enabled`, `channel_id` (an email channel of that org), `recipients` (optional override), `weekday` (0=Sun), `hour_utc` |
| `digest_runs` | one row per org per ISO week: `status` (`sending`/`sent`/`failed`), `attempts`, `detail`, `sent_at`; `UNIQUE(org_id, iso_week)` |

The ledger row lands in `alerts_log` with `rule = 'weekly_digest'`, so the same
`sent`-only rule applies: a failed digest never burns a channel cap.

## Invariants

- **The week row is the idempotency.** `ClaimDigestRun` inserts, or takes over a
  `failed` row under the attempt cap, or a `sending` row older than five minutes.
  A `sent` row is never claimable, so a restart cannot duplicate an email.
- The digest reads only the org's own projects. `BuildWeeklyDigest` never names
  another tenant's key, title, count or release.
- A project with no telemetry in the window is marked `quiet`, and an org with no
  events at all renders "Nothing happened this week" — never NaN, never an empty
  table.
- Links come from `settings.alerts_base_url`. Empty means no links at all, not
  broken relative ones.
- Every header value is CR/LF-stripped before it reaches the envelope, so an org
  name cannot inject a `Bcc:` header.
- The message is `multipart/alternative` and bounded to five rows per list; the
  whole exchange shares the 10s SMTP deadline.

## Schedule

Set it at `/digest`: enable, pick the org's email channel, optionally override the
recipients, choose a UTC weekday and hour. "Send digest now" sends immediately and
does **not** touch the week's run row, so pressing it cannot block the scheduled
send. The current ISO week is always kept by retention; older weeks age out with
the rest of the ledger window.

Single-process assumption: one monitor process owns the database. Two processes
against the same file would race the lease at most once per week, and a single
process is the documented deployment (see `DEPLOY.md`).

## Print to PDF

Open `/digest` and use the browser's Print. The print stylesheet hides the nav,
the scope bar, the tabs and every form; what prints is the org's name, the week's
figures, the tables and the footer. A viewer may open the page, so a client who
never logs in can still receive the printed report from whoever runs the org.

## Failure modes

| Symptom | Cause | Fix |
|---|---|---|
| no email this week | the schedule is disabled, the hour has not passed, or the channel is missing | check `/digest`: the run table names the week and the status |
| `failed` repeated 3 times | SMTP refused or timed out | the `detail` carries the sanitized error; fix the channel, then send now |
| the email is empty of tables | the window had no events | that is the quiet state, and it is written as a sentence |
| links 404 | `alerts_base_url` is stale | it is seeded from `-alerts-config`; set it once, then it lives in the database |
