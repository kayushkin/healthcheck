#!/usr/bin/env bash
#
# stores-behind-bridge-selftest — pin where repo-deploy-audit.sh and the card
# scan reach open todos, with stand-ins and no real store:
#   - with no settings, noteboard's /api/items at NOTEBOARD_URL, with no
#     credential, as before the consolidation;
#   - with the host settings file naming the bridge, the bridge's
#     /issues/items with its service token, for a read and a write;
#   - a token the bridge refuses fails the call, and a missing token file stops
#     the load, saying why;
#   - the card scan builds the same two requests.
#
# Usage: scripts/stores-behind-bridge-selftest.sh     (exit 0 = all pinned)

set -euo pipefail

scripts="$(cd "$(dirname "$0")" && pwd)"
work="$(mktemp -d)"
pids=()
cleanup() { for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done; rm -rf "$work"; }
trap cleanup EXIT

failures=0
pass() { echo "ok   - $1"; }
fail() { echo "FAIL - $1"; failures=$((failures + 1)); }

export HOME="$work/home"; mkdir -p "$HOME/.config/healthcheck"
unset HEALTHCHECK_STORES_BRIDGE_URL HEALTHCHECK_STORES_BRIDGE_TOKEN_FILE HEALTHCHECK_SETTINGS_FILE

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }

# stand_in <port> <log> <prefix> <token or "">: answers GET <prefix>… with one
# todo and any write with {"id":"t1"}, logging method, path and token; a
# wrong token is a 401.
stand_in() {
  python3 - "$@" >/dev/null 2>&1 <<'PY' &
import sys
from http.server import BaseHTTPRequestHandler,HTTPServer
port,log,prefix,token=int(sys.argv[1]),sys.argv[2],sys.argv[3],sys.argv[4]
class Handler(BaseHTTPRequestHandler):
    def log_message(self,*args): pass
    def answer(self,method):
        if method!="GET": self.rfile.read(int(self.headers.get("Content-Length",0) or 0))
        sent=self.headers.get("X-LLM-Bridge-Service-Token")
        with open(log,"a") as f: f.write(f"{method} {self.path} token={sent}\n")
        if token and sent!=token: self.send_response(401); self.end_headers(); return
        if not self.path.startswith(prefix): self.send_response(404); self.end_headers(); return
        body=b'[{"id":"t1","title":"a todo","body":"","tags":[]}]' if method=="GET" else b'{"id":"t1"}'
        self.send_response(200); self.send_header("Content-Type","application/json"); self.end_headers(); self.wfile.write(body)
    def do_GET(self): self.answer("GET")
    def do_POST(self): self.answer("POST")
    def do_PATCH(self): self.answer("PATCH")
HTTPServer(("127.0.0.1",port),Handler).serve_forever()
PY
  pids+=($!)
  for _ in $(seq 1 50); do curl -s -o /dev/null "http://127.0.0.1:$1/" && return 0; sleep 0.1; done
  echo "stand-in on $1 did not start"; exit 1
}

noteboard_port="$(free_port)"; bridge_port="$(free_port)"
stand_in "$noteboard_port" "$work/noteboard.log" /api/items ""
stand_in "$bridge_port" "$work/bridge.log" /issues/items bridge-token
export NOTEBOARD_URL="http://127.0.0.1:$noteboard_port"
echo "LLMBRIDGE_SERVICE_TOKEN=bridge-token" >"$work/tokens.env"

# run_lib <commands>: source the library in a fresh shell and run commands.
run_lib() { bash -c ". '$scripts/lib/stores-behind-bridge.sh'; stores_behind_bridge_load || exit 9; $1"; }
read_todos='store_curl -sf "$(todo_items_url)?type=todo&status=open&tag=deploy-regression&limit=5"'
write_todo='store_curl -sf -X PATCH "$(todo_items_url)/t1" -H "Content-Type: application/json" -d "{\"status\":\"done\"}"'

# --- no settings: noteboard, as today -------------------------------------
: >"$work/noteboard.log"; : >"$work/bridge.log"
if run_lib "$read_todos && $write_todo" >"$work/out" 2>&1 \
   && grep -q "^GET /api/items?type=todo&status=open&tag=deploy-regression&limit=5 token=None$" "$work/noteboard.log" \
   && grep -q "^PATCH /api/items/t1 token=None$" "$work/noteboard.log" && [ ! -s "$work/bridge.log" ]; then
  pass "with no settings, todos are read and written at noteboard's /api/items with no credential"
else fail "standalone: $(cat "$work/out") noteboard: $(cat "$work/noteboard.log") bridge: $(cat "$work/bridge.log")"; fi

# --- the settings file names the bridge -----------------------------------
printf 'HEALTHCHECK_STORES_BRIDGE_URL=http://127.0.0.1:%s/\nHEALTHCHECK_STORES_BRIDGE_TOKEN_FILE=%s\n' "$bridge_port" "$work/tokens.env" \
  >"$HOME/.config/healthcheck/settings.env"
: >"$work/noteboard.log"; : >"$work/bridge.log"
if run_lib "$read_todos && $write_todo" >"$work/out" 2>&1 \
   && grep -q "^GET /issues/items?type=todo&status=open&tag=deploy-regression&limit=5 token=bridge-token$" "$work/bridge.log" \
   && grep -q "^PATCH /issues/items/t1 token=bridge-token$" "$work/bridge.log" && [ ! -s "$work/noteboard.log" ]; then
  pass "with the settings file naming the bridge, todos are read and written at /issues/items with the service token"
else fail "behind the bridge: $(cat "$work/out") bridge: $(cat "$work/bridge.log") noteboard: $(cat "$work/noteboard.log")"; fi

if HEALTHCHECK_STORES_BRIDGE_URL= run_lib "$read_todos" >"$work/out" 2>&1 && grep -q "^GET /api/items" "$work/noteboard.log"; then
  pass "an empty HEALTHCHECK_STORES_BRIDGE_URL in the environment overrides the file"
else fail "environment override: $(cat "$work/out")"; fi

echo "LLMBRIDGE_SERVICE_TOKEN=the-wrong-token" >"$work/tokens.env"
if run_lib "$read_todos" >"$work/out" 2>&1; then fail "a token the bridge refuses read todos"
else pass "a token the bridge refuses fails the call"; fi

rm -f "$work/tokens.env"
set +e; run_lib "true" >"$work/out" 2>&1; status=$?; set -e
if [ "$status" -eq 9 ] && grep -q "cannot be read" "$work/out"; then pass "a missing token file stops the load and says why"
else fail "missing token file: status $status, $(cat "$work/out")"; fi

# --- the card scan -----------------------------------------------------------
echo "LLMBRIDGE_SERVICE_TOKEN=bridge-token" >"$work/tokens.env"
card_scan_read='
import importlib.util, json, sys, urllib.request
spec = importlib.util.spec_from_file_location("scan", sys.argv[1])
scan = importlib.util.module_from_spec(spec); spec.loader.exec_module(scan)
print(len(json.load(urllib.request.urlopen(scan.todo_request("type=todo&status=open&limit=1000")))))'
: >"$work/noteboard.log"; : >"$work/bridge.log"
if [ "$(python3 -c "$card_scan_read" "$scripts/card-claims-fixed-on-an-unmerged-branch-scan.py" 2>"$work/out")" = 1 ] \
   && grep -q "^GET /issues/items?type=todo&status=open&limit=1000 token=bridge-token$" "$work/bridge.log"; then
  pass "the card scan reads open todos at the bridge's /issues/items with the service token"
else fail "card scan behind the bridge: $(cat "$work/out") bridge: $(cat "$work/bridge.log")"; fi
rm -f "$HOME/.config/healthcheck/settings.env"
if [ "$(python3 -c "$card_scan_read" "$scripts/card-claims-fixed-on-an-unmerged-branch-scan.py" 2>"$work/out")" = 1 ] \
   && grep -q "^GET /api/items?type=todo&status=open&limit=1000 token=None$" "$work/noteboard.log"; then
  pass "with no settings, the card scan reads noteboard's /api/items"
else fail "card scan standalone: $(cat "$work/out") noteboard: $(cat "$work/noteboard.log")"; fi

echo
if [ "$failures" -eq 0 ]; then echo "all pinned"; else echo "$failures failure(s)"; exit 1; fi
