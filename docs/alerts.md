# Alerts

Channels deliver, rules decide. Both live in SQLite, scoped by org, and both are
managed at **Configure ▸ Alerts** with zero JavaScript.

## Shape

```mermaid
graph LR
  D["dispatcher tick"] --> R["alert_rules<br/>enabled = 1"]
  R --> E{"evaluate"}
  E -->|match| C{"cooldown<br/>(rule,target)"}
  C -->|muted| S["alerts_log<br/>suppressed"]
  C -->|ok| CH["alert_channels<br/>enabled = 1"]
  CH --> SND["sender"]
  SND -->|ok| SENT["alerts_log<br/>sent"]
  SND -->|error| FAIL["alerts_log<br/>failed"]
```

| Table | Holds |
|---|---|
| `alert_channels` | one delivery target: `name`, `type`, `config_json` (vendor fields), `hourly_cap`, `daily_ceiling`, `enabled` |
| `alert_rules` | one trigger: `name`, `type`, `projects_json`, `channel_ids_json`, `params_json`, `cooldown_minutes`, `muted_until`, `enabled` |
| `alerts_log` | delivery history and the cooldown/cap ledger: `channel`, `rule`, `target_key`, `sent_at`, `org_id`, `status`, `detail`, `channel_name`, `rule_name` |

Five channel types: `discord`, `email`, `slack`, `telegram`, `webhook`. Nine rule
types: `new-issue`, `regression`, `count-window`, `p95-latency`, `heartbeat`,
`missed_run`, `query_slow`, `span_unreported`, `release_regression`.

## Invariants

- **Only `status = 'sent'` starts a cooldown or counts against a cap.** A `failed`
  row must retry; a `suppressed` row must not spend the channel's budget.
- The cooldown is decided once per `(rule, target)` before the fan-out, so a second
  channel is never silenced by the first one's success.
- A muted rule sends nothing and writes one `suppressed` row (`detail = 'muted'`)
  per window, gated by the any-status ledger so it cannot write one row per tick.
- A failed send stores a sanitized error: every `http(s)://…` run is replaced with
  `<url redacted>`, because a webhook secret lives in the URL, not in a field.
- A rule may name only its own org's channels, and a project that exists elsewhere.
  A project nobody has reported yet is allowed — a config may name next week's one.
- Deleting a channel a rule still uses is refused (`ErrAlertChannelInUse`).
  Silently disarming the rule is the failure nobody notices.
- \`-alerts-config\` is a **one-time seed**, not the live configuration.

## The seed rule

On boot, with `-alerts-config` set:

1. If `settings.alerts_config_seeded = '1'`, stop. The file is never read again.
2. If the DB already holds any channel or rule row, write the sentinel and stop.
   An operator's configuration always wins over a file.
3. Otherwise insert its channels and rules into org 1 (`DefaultOrgID`), copy
   `base_url` and `tick_seconds` into `settings`, and write the sentinel.

The dispatcher runs on every boot and reads SQLite each tick, whether or not the
flag was passed: with no channels it has nothing to send, and the first channel
added in the UI works without a restart.

## Failure modes

| Symptom | Cause | Fix |
|---|---|---|
| no alerts, history empty | no enabled channel, or the rule's channels were deleted | check the channel's `enabled` state |
| history full of `failed` | sender rejected the payload | the row carries the sanitized error and the response body |
| a rule never fires | `muted_until` in the future, or the project key is not the one reporting | unmute, then check the project selector |
| every alert suppressed | the rule is muted and the operator forgot | the mute presets are visible on the rule row |

## Operations

Add a channel, press **Send test**, read the row in Delivery history. Then add a
rule, choose projects and channels, and set a cooldown. Retune with
`MONITOR_ALERTS_*` only for the seed; after that the page is authoritative.
Delivery history is pruned by `RunRetention` on the same window as the rest of
the ledger.
