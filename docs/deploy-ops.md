# Deploy operations

The half of deployment that never runs on day one, kept out of `DEPLOY.md` so
that file stays readable on the day it matters. Everything here is
copy-pasteable from the host that runs the instance.

## Senders are never enabled silently

The #145 discipline: **every sender is off until an operator switches it on.**
An install enables nothing, and no `docker compose up` starts shipping
telemetry anywhere. Enabling a sender is always one explicit line in the
producer's environment:

| Producer | Variable |
|---|---|
| Laravel logs | `LOG_STACK` gains `monitor` |
| Laravel exceptions | `SENTRY_LARAVEL_DSN` |
| xhprof callgraphs | `PROFILER_ENDPOINT` |
| Laravel timing / MonitorClient | `NIGHTPOST_ENDPOINT` |
| SvelteKit reporter | `NIGHTPOST_URL` |

Removing the variable turns the sender off again. Nothing is inferred, and no
installer writes these for you.

## Upgrading

```sh
git pull
docker compose up -d --build     # migrations run at boot
docker compose exec monitor wget -qO- http://127.0.0.1:8000/ready
```

- **Migrations are additive and run automatically at boot** (`ALTER TABLE ADD
  COLUMN`, `CREATE TABLE IF NOT EXISTS`, with a `PRAGMA user_version` guard).
  No manual step, and a downgrade ignores the new columns rather than failing.
- **Settings saved in the UI win over flags.** CLI flags are import-once
  defaults: they seed a key that has never been saved, and after that the stored
  value is authoritative — including across this file being re-applied. To
  force a flag value, change it on `/settings`.
- **Back up the volume before upgrading.** SQLite in WAL mode plus a running
  writer means a copy of `monitor.db` alone can be torn; copy
  `monitor.db`, `-wal` and `-shm` together, or stop the container first.
- **Alerts moved into the database (schema 2026-12).** A `-alerts-config` file is
  now a one-time seed: on the first boot of this version its channels and rules
  are copied into org 1 and a `alerts_config_seeded` sentinel is written. Later
  edits to that file change nothing — manage the channels and rules at
  Configure ▸ Alerts, or press **Send test** to prove a channel still works.
  The dispatcher runs on every boot now, so an install with no flag still
  delivers once a channel exists. Existing `alerts_log` rows read as `sent`
  and keep their cooldowns.
- **Removed things stay removed.** The pre-#145 observability sink was deleted
  outright: a stale `LOG_STACK` entry naming it now fails log resolution. Check
  producer env for a leftover sink entry when upgrading an older install.

## Upgrading to schema v2 — `monitor --fresh`

**Schema v2 is breaking.** A v1 volume is not migrated in place; `monitor --fresh`
is the documented upgrade path. The journeys model adds services, routes, spans,
journeys, journey_hops and sessions.

`monitor --fresh` deletes the database files before it opens the store:

| File | Why it goes, in this order |
|---|---|
| `monitor.db-wal` | sidecars first: deleting the main file while a WAL lives can resurrect stale pages |
| `monitor.db-shm` | same reason, and it is gone before the file it shares |
| `monitor.db` | the v1 schema itself |

The next boot creates the v2 schema from scratch. Nothing is carried across.

**What it destroys:**

- every issue and every occurrence behind it;
- every log line, every profile and every hotspot;
- every slow-query aggregate, job row and release marker;
- and with them the keys, organisations, admin users and saved settings.

An install whose history matters does not run this command. Decide that before
you type it, not after.

Run it once, on an install whose data you have accepted losing:

```sh
# compose: stop first, so one writer owns the volume
docker compose stop monitor
docker compose run --rm monitor --fresh
docker compose up -d

# bare docker; the image's WORKDIR is /data, so -db defaults to the volume
docker run --rm -v np-data:/data ghcr.io/iniznet/nightpost:latest --fresh

# from source
./monitor --fresh -db ./monitor.db
```

`--fresh` deletes, then boots normally. Both container forms above run the
service in the foreground.

Stop them with Ctrl-C at the ready line, then start the container for real.
From source, the flag on a normal start is enough.

- Use it when the volume predates v2, or when a store is corrupt past a restore.
- Do not use it as a routine upgrade: later migrations are additive and run at boot.
- A rollback is this same operation — the previous image against a fresh volume.

## Recovering access

```sh
docker compose exec monitor monitor -db /data/monitor.db -reset-admin you@example.com
docker compose exec monitor cat /data/admin-reset.txt   # mode 0600, read then delete
```

The password is written to a file and the path is logged; it is never printed,
because container stdout lands in the json-file log and would keep the
credential for that log's whole rotation window.
