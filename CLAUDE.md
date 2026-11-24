# About healthcheck

## What it owns

Infrastructure health monitoring. HTTP checks, systemd monitoring, version drift detection, status API with alerting. Since 2026-09-10 each row of `GET /api/status` also carries what was checked — `unit` and `system_unit` for a systemd check, `url` for an http one — which is what llm-bridge-server's service inventory joins on to find the process.

## Where this prompt lives

These sections are stored in agent-store as a project prompt collection and rendered, with identical text, to `AGENTS.md` and `CLAUDE.md` at the root of this repo, so that whichever file a harness reads it gets the same thing. Edit them on dash `/files`, or edit either rendered file: the 15-minute scan carries the edit back into the sections and out to the other file. The host prompt keeps one row for this repo with only what an agent elsewhere needs.

# Access and operations

## Running it, and what a failing check does

The user unit `healthcheck.service` runs the installed binary with `-config` pointing at this repo's own `config.yaml`, so that file is the live list of checks, and its `listen_addr` binds `127.0.0.1:8099`. The service reloads nothing on a signal (`main.go` handles only SIGINT and SIGTERM), so a change to `config.yaml` takes effect when `./deploy.sh` restarts the unit. A check may set `auto_restart: true`, which restarts its systemd unit when it fails; a check that reports `misconfigured` is never restarted. After `alert_threshold` failures in a row, the alerter appends to the alerts log named in `log_file` and publishes `health.status_change`, `health.persistent_alert`, `health.cc_agent_exhausted` or `health.restart` on NATS (`alerter/alerter.go`).

## Machine health checks

`machine_health` in `config.yaml` turns on checks of every machine llm-bridge-server knows, and of the machines on its connected servers (`checker/machine_health.go`). Each check interval it reads `GET /machines/stats`, `GET /peer-connections` and `/peer-connections/{id}/proxy/machines/stats` with `X-LLM-Bridge-Service-Token` from `LLMBRIDGE_SERVICE_TOKEN`, and adds one resource per drive (`machine_drive`), battery (`machine_battery`), machine (`machine_reporting`) and source (`machine_stats_source`) to `/api/status`, keyed by the bridges' ids and alerted through the same path as `disk-root`. A battery's `usage_pct` is the charge used (100 minus the charge), so "at or above the threshold" holds for every row; it alerts only while discharging. A sample older than `stale_after` is not judged; the machine's silence alerts only when `always_on_machines` lists it. A connected server that answers 404 has no machine stats yet and is logged once; 401 or 403 alerts; anything else, such as a peer that is asleep, shows as unknown. The bridge's JSON types are mirrored in that file, because healthcheck does not import llm-bridge.

## Swap, sustained CPU, deep health and Discord

Besides `disk` and `memory`, a resource may be `swap` (share of swap in use; a host with no swap reads 0% and is up) or `sustained_cpu_busy` (whole-host busy share from `/proc/stat` over `window`, default 80% over 2h). The CPU check is `unknown` until its samples span the whole window, so it says nothing for that long after a restart, and a burst shorter than the window cannot reach the threshold. Only `disk` and `memory` may set `cc_agent`; `LoadConfig` refuses it on the others, and refuses an unknown resource type (`checker/host_resources.go`).

`deep_health` in `config.yaml` turns on `GET /api/deep-health`: 200 or 503 with exactly `{"ok","checked_at","failing"}`, where `failing` holds fixed codes: `stale` (no full check pass finished in two check intervals), `memory` (a memory resource is down) and `bridge` (the `bridge_service_check` service is down, or the "machine stats from this server" resource's last read failed, which a bridge deploy causes for a minute). This one route is published to the internet without a login, so its body must never carry names, readings or errors; every other route stays on loopback. Who calls it and at what public address is in the noteboard note tagged `healthcheck` and `outside-probe`.

`discord_alerts.checks` lists the checks whose going down and recovering are posted to Discord (`alerter/discord.go`): one post when a check goes down, at most one down post per check per 30 minutes, and one when it recovers. It posts as a Discord bot (`internal/discordbot`: `POST /channels/{id}/messages` with `Authorization: Bot <token>`) to the channel in `HEALTHCHECK_DISCORD_CHANNEL_ID`, with the token in `HEALTHCHECK_DISCORD_BOT_TOKEN`; a direct message is a channel too, so the id may be a DM channel's. Both come from a host-local drop-in of mode 600. Both unset means nothing posts and nothing fails (the journal says "Discord alerts off"); exactly one set, or a channel id that is not all digits, fails at load. A name in the list that is not a check in the file fails at load.

## The outside probe

`cmd/outside-probe` runs on a different machine and is the alert path for when this host is too sick to send its own. Every `OUTSIDE_PROBE_INTERVAL` (60s) it GETs `OUTSIDE_PROBE_URL` with `OUTSIDE_PROBE_TIMEOUT` (10s); a timeout, a connection error, a non-200 answer or `ok: false` is a failure. After `OUTSIDE_PROBE_FAILURES_BEFORE_ALERT` (3) in a row it posts as a Discord bot, with the token in `OUTSIDE_PROBE_DISCORD_BOT_TOKEN`, to the channel in `OUTSIDE_PROBE_DISCORD_CHANNEL_ID`; it repeats every `OUTSIDE_PROBE_REPEAT_EVERY` (15m) while the host stays down, and posts once on recovery; a post that fails is tried again on the next check. It refuses to start without the token or the channel id, or with a channel id that is not all digits. Each setting but the token can also be a flag. It imports only the standard library and `internal/discordbot`. `deploy/outside-probe.service` is its user unit; it reads `%h/.config/outside-probe/outside-probe.env` and will not start without it. Where it is installed is in the noteboard note above.
