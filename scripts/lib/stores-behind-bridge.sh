#!/usr/bin/env bash
#
# stores-behind-bridge.sh — where healthcheck's scripts reach the stores that
# llm-bridge-server's consolidation absorbs: at each store's own address, as
# today, or behind the bridge with its service token.
#
# Two settings decide it, read from the environment first and then from the
# host-local settings file (HEALTHCHECK_SETTINGS_FILE, by default
# ~/.config/healthcheck/settings.env, KEY=value lines, read and never sourced):
#
#   HEALTHCHECK_STORES_BRIDGE_URL         the bridge's address. Empty (the
#                                         default): every store at its own
#                                         address, with no credential.
#   HEALTHCHECK_STORES_BRIDGE_TOKEN_FILE  a file holding LLMBRIDGE_SERVICE_TOKEN=,
#                                         by default ~/.config/principal-gating-tokens.env.
#
# The landing's switch-callers phase writes the settings file. deploy-gate.sh
# reads the same two settings with its own copy of healthcheck_setting,
# because it is installed as one file in ~/bin and cannot source this one.
#
# Source it as:
#     . "$(dirname "${BASH_SOURCE[0]}")/lib/stores-behind-bridge.sh"
# then call stores_behind_bridge_load once; it fails, saying why, when the
# bridge is named and its token cannot be read.

HEALTHCHECK_SETTINGS_FILE="${HEALTHCHECK_SETTINGS_FILE:-$HOME/.config/healthcheck/settings.env}"

# healthcheck_setting <name> — the variable from the environment when set,
# else its line in the settings file, else empty.
healthcheck_setting() {
  local name="$1"
  if [ -n "${!name+x}" ]; then printf '%s' "${!name}"; return 0; fi
  [ -f "$HEALTHCHECK_SETTINGS_FILE" ] || return 0
  sed -n "s/^$name=//p" "$HEALTHCHECK_SETTINGS_FILE" | tail -1
}

# stores_behind_bridge_load — sets STORES_BRIDGE_URL (empty: standalone) and,
# when it is set, STORES_BRIDGE_TOKEN.
stores_behind_bridge_load() {
  local token_file
  STORES_BRIDGE_URL="$(healthcheck_setting HEALTHCHECK_STORES_BRIDGE_URL)"
  STORES_BRIDGE_URL="${STORES_BRIDGE_URL%/}"
  STORES_BRIDGE_TOKEN=""
  [ -n "$STORES_BRIDGE_URL" ] || return 0
  token_file="$(healthcheck_setting HEALTHCHECK_STORES_BRIDGE_TOKEN_FILE)"
  token_file="${token_file:-$HOME/.config/principal-gating-tokens.env}"
  if [ ! -r "$token_file" ]; then
    echo "stores-behind-bridge: HEALTHCHECK_STORES_BRIDGE_URL names the bridge, and $token_file, which should hold its service token, cannot be read" >&2
    return 1
  fi
  STORES_BRIDGE_TOKEN="$(sed -n 's/^LLMBRIDGE_SERVICE_TOKEN=//p' "$token_file" | head -1)"
  if [ -z "$STORES_BRIDGE_TOKEN" ]; then
    echo "stores-behind-bridge: $token_file holds no LLMBRIDGE_SERVICE_TOKEN" >&2
    return 1
  fi
}

# todo_items_url — where open todos live: noteboard's /api/items on its own,
# the bridge's /issues/items once the consolidation made todos issues.
todo_items_url() {
  if [ -n "$STORES_BRIDGE_URL" ]; then
    printf '%s/issues/items' "$STORES_BRIDGE_URL"
  else
    printf '%s/api/items' "${NOTEBOARD_URL:-http://localhost:8191}"
  fi
}

# store_curl <curl arguments> — curl with the bridge's service token when the
# stores are behind the bridge. The token is read from a file descriptor, never
# put on a command line.
store_curl() {
  if [ -n "$STORES_BRIDGE_TOKEN" ]; then
    curl -H @<(printf 'X-LLM-Bridge-Service-Token: %s\n' "$STORES_BRIDGE_TOKEN") "$@"
  else
    curl "$@"
  fi
}
