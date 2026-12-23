#!/usr/bin/env bash
# database-dump-copy-status.sh: say whether a database dump reached another
# machine recently. The job that copies each night's dump away writes one JSON
# object after every copy that finished: {"dump": <name>, "finished_at": <unix
# seconds>, "host": <where it went>}. No dump, a copy that failed and a job
# someone switched off all look the same here: the last good copy gets old.
# Prints a line starting with "ok" and exits 0, or says what is wrong and exits 1.
set -uo pipefail
status_file="${DATABASE_DUMP_COPY_STATUS_FILE:-$HOME/.local/state/database-dump-copy/last-success.json}"
max_age_hours="${DATABASE_DUMP_COPY_MAX_AGE_HOURS:-30}"

[[ -r "$status_file" ]] || { echo "FAIL: no database dump has been copied off this machine ($status_file missing)"; exit 1; }
line="$(jq -er --argjson now "$(date +%s)" --argjson max_hours "$max_age_hours" '
  (($now - .finished_at) / 3600) as $age
  | if $age > $max_hours then
      "FAIL: the last database dump copied to \(.host) was \(.dump), \($age|floor)h ago (limit \($max_hours)h)"
    else
      "ok: \(.dump) copied to \(.host) \($age*10|floor/10)h ago"
    end' "$status_file")" || { echo "FAIL: cannot read $status_file"; exit 1; }
echo "$line"
[[ "$line" == ok:* ]]
