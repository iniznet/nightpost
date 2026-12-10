# Storage retention

What the database keeps, what it drops, and on what clock. Every delete runs in 500-row chunks
inside the retention ticker, because the single SQLite WAL writer is shared with ingest.

## Shape

```mermaid
graph LR
  A[retention ticker] --> B[age prunes: 500-row chunks]
  B --> C[occurrences, profiles caps]
  B --> D[spans, sessions, envelopes]
  B --> E[journeys then orphan hops]
  C --> F[archive stale issues]
  D --> F
  E --> F
  F --> G[wal_checkpoint TRUNCATE]
```

## Policy

| Table | Policy | Window |
|---|---|---|
| `occurrences` | age-pruned, then capped per issue | `retention_days`, 50 per issue |
| `profiles` | cap-pruned per project | `profiles_per_project` |
| `spans` | age-pruned by `start_ms` (epoch millis) | `retention_days` |
| `sessions` | age-pruned by `started_at` | `retention_days` |
| `raw_envelopes` | age-pruned by `received_at` | `retention_days` |
| `journeys` | age-pruned by `last_seen_at` | `retention_days` |
| `journey_hops` | swept when the journey is gone, plus orphans | follows `journeys` |
| `alerts_log` | age-pruned | `retention_days` |
| `query_stats`, `job_stats` | age-pruned | `retention_days` |
| `digest_runs` | age-pruned, current ISO week always kept | `retention_days` |
| `issues` | **archived, never deleted** | `retention_days` |
| `admin_actions` | age-pruned **with a 365-day floor**, in 500-row chunks | `max(retention_days, 365)` |
| `users`, `orgs`, `projects` | retained: configuration | — |
| `share_links`, `alert_channels`, `alert_rules`, `org_digest_settings`, `settings` | retained: configuration | — |

## Invariants

- Issues are the defect list, not telemetry: retention archives them, a recurrence un-archives.
- No index is added to a high-write table for retention. The cutoff queries use the existing shape
  or a chunked scan; a prior index cost 31% of ingest throughput and was rejected.
- Every prune is bounded: `DELETE ... WHERE id IN (SELECT id ... LIMIT 500)` in a loop, never one
  statement over a whole table.
- The WAL checkpoint runs after every prune in the same cycle, so freed pages leave with it.
- Configuration rows are never touched. The audit ledger is pruned only past its own floor.
- `admin_actions` has a **365-day floor** (`auditFloorDays`): a 14-day telemetry window prunes
  occurrences at 14 days and audit rows at 365. The ledger answers "who closed this, and why",
  which is accountability, not telemetry. A multi-year install still stays bounded, because the
  floor is a minimum age, not an exemption.

## Failure modes

| Symptom | Cause | Response |
|---|---|---|
| A table keeps growing | Retention ticker is not running | Check the process log for `retention:` |
| Ingest stalls during retention | A chunk is too large | Keep 500; never raise it without measuring |
| A fresh journey disappears | Its `last_seen_at` is older than the window | Raise `retention_days` |
| An archived issue returns | A recurrence un-archived it | Correct: history is kept |

## Operations

- `RunRetention(days, keepProfiles)` returns one line with every count; it is logged by the
  retention ticker.
- `MONITOR_SCALE=1 go test ./internal/store -run TestScaleLatency` is the throughput gate: it
  reports buckets, ingest rate and the retention duration.
