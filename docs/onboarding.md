# Onboarding a project

This page is for the operator who has just registered a client project. It answers one question:
is the producer actually talking to this install, and if not, why. Configure ▸ Keys owns the
surface; `/keys/setup?project={key}` owns the verdict.

## Shape

```mermaid
graph TD
  A[Configure - Keys: create project] --> B[key issued once]
  B --> C[/keys/setup?project=key/]
  C --> D{verdict}
  D -->|Auth failing| E[fix X-Monitor-Key or Bearer]
  D -->|CORS blocked| F[set the project Browser origin]
  D -->|Throttled| G[raise the ceiling or batch]
  D -->|Rejected payload| H[fix content type, JSON shape, size]
  D -->|Connected| I[check the six-signal list]
  D -->|Waiting| J[run the curl smoke test]
```

Creating a project issues its ingest key, invalidates the key-gate cache immediately, and audits
`project.create`. Admission never waits for the 5 s cache TTL. The key is rendered once, in the
response to the create request; it is never stored in the page or shown again.

## Invariants

- Counters are per process and labelled **since restart**: accepted, auth rejected, CORS blocked,
  throttled, rejected payload. They reset on restart and are never persisted.
- Per-signal last-seen (`error`, `profile`, `query`, `job`, `release`, `log`) is persisted in
  `project_telemetry_state` and survives a restart. The flush runs every 60 s for dirty projects
  only, plus once on shutdown. No ingest request writes SQLite for diagnostics.
- The registry is bounded: a named entry exists only for a registered project. Any other name,
  including a flood of unique bogus slugs, lands in one fixed `_unknown` bucket.
- `_unknown` is global. It is rendered only on the super-admin Settings page, labelled as the
  global bucket for unregistered names. An org page never shows it.
- The presented ingest key is never read into a log, a row or a page. The setup page shows
  `<INGEST_KEY>` as a placeholder.

## Verdicts

The most recent refusal decides, not a fixed order: an old auth failure must not mask a CORS block
that started a minute ago.

| Verdict | Meaning | Operator action |
|---|---|---|
| Auth failing | A request was refused for a missing or wrong key | Send the project key as `X-Monitor-Key` (or `Authorization: Bearer`) |
| CORS blocked | A browser origin is not on this project's allowlist | Set the project's Browser origin; never use a wildcard |
| Throttled | The ingest budget or the auto-provision limit refused the project | Raise the ceiling at Settings, or batch the producer |
| Rejected payload | The handler refused the body after admission | Check content type, JSON shape, body size |
| Connected | At least one signal is stored | Read the six-signal checklist below the verdict |
| Waiting for first event | Nothing arrived and nothing was refused | Run the curl smoke test from the producer's host |

A refusal is counted apart from acceptance, so `Waiting for first event` never hides a producer
that is being refused.

## Failure modes

| Symptom | Cause | Response |
|---|---|---|
| Create answers a duplicate message | The key already exists, in this org or another | Pick another key; a project is never re-homed silently |
| `403` on `/keys`, `/keys/setup`, `/keys/create` | The caller's role is `viewer` | Ask an org owner or admin |
| `404` on `/keys/setup?project=…` | The project is outside the caller's org, or unknown | No existence is confirmed across tenants |
| Every counter is zero after a restart | Counters are in-memory by design | Last-seen is the restart-safe field |

## Operations

- **Recheck** is a plain page reload; there is no polling and no JavaScript. The page reads the
  live registry on every request.
- Instance-wide ingest health, including `_unknown`, is on Settings for a super-admin.
- Occurrence-cap drops stay a single global number: the cap site does not carry a project key, so
  no per-project drop figure is invented.
