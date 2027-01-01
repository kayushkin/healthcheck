#!/usr/bin/env bash
#
# deploy-gate-selftest — pin how deploy-gate behaves on a fresh host, where
# neither ~/bin/deploy-gate nor repo-store exists yet, without touching ~/repos
# or the real repo-store.
#
# Each case builds throwaway clones under a temp directory (each with a bare
# origin) and, where a case needs one, a stand-in repo-store: a small Python
# server holding repos and deployments in memory, on a free loopback port.
#
# What it pins:
#   - install puts the gate in place from a clean, pushed healthcheck clone with
#     no repo-store, and refuses a dirty one;
#   - with repo-store down, repo-store's own tree passes check (all other checks
#     still run), and record registers it and its siblings once it is up;
#   - with repo-store down, any other repo is refused, naming repo-store;
#   - an unregistered sibling is refused until register runs, then passes;
#   - a second clone of a registered repo is refused by check and by register;
#   - a detached deploy's report waits for a bridge that is still starting, and
#     gives up with a reason when the bridge stays down; it names the recorded
#     revision rather than a later HEAD, and names no revision when neither a
#     check nor record established one;
#   - two detached deploys with one log path each write their own file, and the
#     second does not empty the first's;
#   - with the host settings file naming the bridge, check, status and record
#     reach repo-store at the bridge's /repos/ with its service token, a refused
#     token or a missing token file is a refusal, and an empty environment
#     variable puts repo-store back at REPO_STORE_URL;
#   - record writes a built artifact revision that deploy.sh passes through
#     DEPLOY_GATE_BUILT_REVISION. It remains clean when HEAD moves after that
#     artifact was built, flags a missing or different artifact revision, and
#     never falls back to HEAD when neither a check nor an artifact identifies
#     what was deployed;
#   - a deploy that commits its own build output, pushes it and checks again
#     records the commit it ends on, the tip of origin/main, with no flag; the
#     second check refuses a build commit that was not pushed, and no row is
#     written;
#   - record flags a row whose binary is stamped vcs.modified=true
#     (DEPLOY_GATE_BUILT_MODIFIED), and a Go tree's row that passes a revision
#     but no vcs.modified; a tree with no go.mod may leave it unset; check warns
#     about untracked files and lets the deploy go ahead; detach carries it;
#   - with a build agent installed, check asks it about the fit tree with its
#     commit and deploy run; its "not now" stops the deploy before the build,
#     an agent that fails does not, and an unfit tree is never asked about.
#
# Usage: scripts/deploy-gate-selftest.sh     (exit 0 = all pinned)

set -euo pipefail

gate="$(cd "$(dirname "$0")" && pwd)/deploy-gate.sh"
work="$(mktemp -d)"
server_pid=""
cleanup() { [ -n "$server_pid" ] && kill "$server_pid" 2>/dev/null; rm -rf "$work"; }
trap cleanup EXIT

failures=0
pass() { echo "ok   - $1"; }
fail() { echo "FAIL - $1"; failures=$((failures + 1)); }

export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
export HOME="$work/home"; mkdir -p "$HOME"
export GOFLAGS=-mod=mod GOWORK=off
unset LLM_BRIDGE_SESSION_ID DEPLOY_GATE_OVERRIDE CLAUDE_CODE_SESSION_ID AI_AGENT

port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
export REPO_STORE_URL="http://127.0.0.1:$port"

# make_repo <name> <module> [replace-target]... — a clone at $work/repos/<name>
# with a pushed main, whose go.mod replaces each target with ../<target>.
make_repo() {
  local name="$1" module="$2"; shift 2
  local bare="$work/origins/$name.git" tree="$work/repos/$name"
  git init -q --bare -b main "$bare"
  git init -q -b main "$tree"
  { echo "module $module"; echo; echo "go 1.21"; for target in "$@"; do echo "replace example.com/$target => ../$target"; done; } >"$tree/go.mod"
  if [ "$module" = "github.com/kayushkin/healthcheck" ]; then mkdir -p "$tree/scripts"; cp "$gate" "$tree/scripts/deploy-gate.sh"; fi
  git -C "$tree" add -A; git -C "$tree" commit -qm init
  git -C "$tree" remote add origin "$bare"
  git -C "$tree" push -q -u origin main
  git -C "$tree" remote set-head origin main
}

start_repo_store() {
  python3 - "$port" >"$work/repo-store.log" 2>&1 <<'PY' &
import json,sys,urllib.parse
from http.server import BaseHTTPRequestHandler,HTTPServer
repos=[]; deployments=[]
class H(BaseHTTPRequestHandler):
    def log_message(self,*a): pass
    def send(self,code,body):
        data=json.dumps(body).encode(); self.send_response(code)
        self.send_header("Content-Type","application/json"); self.send_header("Content-Length",str(len(data))); self.end_headers(); self.wfile.write(data)
    def do_GET(self):
        u=urllib.parse.urlparse(self.path); q=urllib.parse.parse_qs(u.query)
        if u.path=="/health": return self.send(200,{"ok":True})
        if u.path=="/by-path":
            for r in repos:
                if r["path"]==q.get("path",[""])[0]: return self.send(200,r)
            return self.send(404,{"error":"not found"})
        if u.path.startswith("/repos/by-name/"):
            for r in repos:
                if r["name"]==u.path.rsplit("/",1)[1]: return self.send(200,r)
            return self.send(404,{"error":"not found"})
        if u.path=="/deployments":
            rid=int(q["repo_id"][0]); return self.send(200,[d for d in deployments if d["repo_id"]==rid][::-1][:1])
        if u.path=="/repos": return self.send(200,repos)
        self.send(404,{"error":"no route"})
    def do_POST(self):
        body=json.loads(self.rfile.read(int(self.headers["Content-Length"])) or b"{}")
        if self.path=="/repos":
            r={"id":len(repos)+1,"name":body["name"],"path":body["path"]}; repos.append(r); return self.send(201,r)
        if self.path.startswith("/repos/") and self.path.endswith("/deployments"):
            d=dict(body,repo_id=int(self.path.split("/")[2]),created_at=0); deployments.append(d); return self.send(201,d)
        self.send(404,{"error":"no route"})
HTTPServer(("127.0.0.1",int(sys.argv[1])),H).serve_forever()
PY
  server_pid=$!
  for _ in $(seq 1 50); do curl -sf "$REPO_STORE_URL/health" >/dev/null 2>&1 && return 0; sleep 0.1; done
  echo "stand-in repo-store did not start"; cat "$work/repo-store.log"; exit 1
}

registered() { curl -sf "$REPO_STORE_URL/by-path?path=$(python3 -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1]))' "$1")" >/dev/null; }

make_repo healthcheck github.com/kayushkin/healthcheck
make_repo dependency example.com/dependency
make_repo repo-store github.com/kayushkin/repo-store dependency
make_repo some-store example.com/some-store dependency other-dependency
make_repo other-dependency example.com/other-dependency

# --- install, with no repo-store --------------------------------------------
export DEPLOY_GATE_INSTALL_PATH="$work/home/bin/deploy-gate"
if (cd "$work/repos/healthcheck" && "$gate" install) >"$work/out" 2>&1 && [ -x "$DEPLOY_GATE_INSTALL_PATH" ]; then
  pass "install works from a clean, pushed healthcheck clone with no repo-store"
else fail "install from a clean healthcheck clone: $(cat "$work/out")"; fi
echo "# dirty" >>"$work/repos/healthcheck/go.mod"
if (cd "$work/repos/healthcheck" && "$gate" install) >"$work/out" 2>&1; then fail "install from a dirty clone was allowed"
else pass "install refuses a dirty healthcheck clone"; fi
git -C "$work/repos/healthcheck" checkout -q go.mod
if (cd "$work/repos/dependency" && "$gate" install) >"$work/out" 2>&1; then fail "install from a non-healthcheck repo was allowed"
else pass "install refuses a tree that is not healthcheck"; fi

# --- repo-store down ---------------------------------------------------------
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1; then fail "check passed some-store with repo-store down"
elif grep -q "repo-store at .* does not answer" "$work/out"; then pass "with repo-store down, another repo is refused and the reason names repo-store"
else fail "with repo-store down, the refusal does not name repo-store: $(cat "$work/out")"; fi

if (cd "$work/repos/repo-store" && "$gate" check) >"$work/out" 2>&1; then pass "with repo-store down, repo-store's own clean tree passes check"
else fail "repo-store's own tree was refused with repo-store down: $(cat "$work/out")"; fi

echo "// dirty" >>"$work/repos/dependency/go.mod"
if (cd "$work/repos/repo-store" && "$gate" check) >"$work/out" 2>&1; then fail "repo-store passed with a dirty sibling while bootstrapping"
else pass "bootstrapping repo-store still refuses a dirty sibling"; fi
git -C "$work/repos/dependency" checkout -q go.mod

# --- repo-store comes up; record registers it and its siblings ----------------
start_repo_store
if (cd "$work/repos/repo-store" && "$gate" record) >"$work/out" 2>&1 \
   && registered "$work/repos/repo-store" && registered "$work/repos/dependency"; then
  pass "record registers repo-store and its sibling once repo-store answers"
else fail "record after bootstrap: $(cat "$work/out")"; fi
if grep -q "OVERRIDE\|recorded without a passing check" "$work/out"; then fail "bootstrap record was written as an override: $(cat "$work/out")"
else pass "bootstrap record is clean, not an override"; fi

# --- an unregistered sibling, then register ----------------------------------
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1; then fail "some-store passed with an unregistered sibling"
elif grep -q "other-dependency, which is not registered with repo-store: .*run deploy-gate register" "$work/out"; then pass "an unregistered sibling is refused, and the reason says to run register"
else fail "unregistered sibling refusal: $(cat "$work/out")"; fi

if (cd "$work/repos/some-store" && "$gate" register) >"$work/out" 2>&1 \
   && registered "$work/repos/some-store" && registered "$work/repos/other-dependency"; then
  pass "register registers the tree and its unregistered sibling"
else fail "register: $(cat "$work/out")"; fi
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1; then pass "after register, some-store passes check"
else fail "after register: $(cat "$work/out")"; fi

# --- a second clone ----------------------------------------------------------
git clone -q "$work/origins/dependency.git" "$work/elsewhere/dependency"
make_repo user-of-copy example.com/user-of-copy
sed -i 's#^go 1.21#go 1.21\nreplace example.com/dependency => ../../elsewhere/dependency#' "$work/repos/user-of-copy/go.mod"
git -C "$work/repos/user-of-copy" commit -qam "use the copy"; git -C "$work/repos/user-of-copy" push -q
if (cd "$work/repos/user-of-copy" && "$gate" register) >"$work/out" 2>&1; then fail "register accepted a second clone"
elif grep -q "repo-store has dependency at" "$work/out"; then pass "register refuses a second clone of a registered repo"
else fail "second clone register: $(cat "$work/out")"; fi
if (cd "$work/repos/user-of-copy" && "$gate" check) >"$work/out" 2>&1; then fail "check passed a build that reads a second clone"
elif grep -q "is a second clone: repo-store has dependency at" "$work/out"; then pass "check refuses a build that reads a second clone"
else fail "second clone check: $(cat "$work/out")"; fi

# --- repo-store behind llm-bridge-server -------------------------------------
# After the consolidation repo-store answers at the bridge's /repos/ prefix and
# only to the bridge's service token. A stand-in bridge forwards /repos/<rest>
# to the stand-in repo-store's /<rest> when the token is right, answers 401
# when it is not, and logs each path it was asked.
store_bridge_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
python3 - "$store_bridge_port" "$REPO_STORE_URL" "$work/store-bridge-asked" >"$work/store-bridge.log" 2>&1 <<'PY' &
import sys,urllib.request,urllib.error
from http.server import BaseHTTPRequestHandler,HTTPServer
port,store,asked=int(sys.argv[1]),sys.argv[2],sys.argv[3]
class Handler(BaseHTTPRequestHandler):
    def log_message(self,*args): pass
    def forward(self,method):
        body=self.rfile.read(int(self.headers.get("Content-Length",0) or 0)) if method=="POST" else None
        with open(asked,"a") as f: f.write(method+" "+self.path+" token="+str(self.headers.get("X-LLM-Bridge-Service-Token"))+"\n")
        if self.headers.get("X-LLM-Bridge-Service-Token")!="store-bridge-token":
            self.send_response(401); self.end_headers(); return
        if not self.path.startswith("/repos/"):
            self.send_response(404); self.end_headers(); return
        request=urllib.request.Request(store+self.path[len("/repos"):],data=body,method=method,headers={"Content-Type":"application/json"})
        try: response=urllib.request.urlopen(request); code,data=response.status,response.read()
        except urllib.error.HTTPError as error: code,data=error.code,error.read()
        self.send_response(code); self.send_header("Content-Type","application/json"); self.end_headers(); self.wfile.write(data)
    def do_GET(self): self.forward("GET")
    def do_POST(self): self.forward("POST")
HTTPServer(("127.0.0.1",port),Handler).serve_forever()
PY
store_bridge_pid=$!
for _ in $(seq 1 50); do curl -s -o /dev/null "http://127.0.0.1:$store_bridge_port/" && break; sleep 0.1; done
mkdir -p "$HOME/.config/healthcheck"
echo "LLMBRIDGE_SERVICE_TOKEN=store-bridge-token" >"$work/store-bridge-tokens.env"
printf 'HEALTHCHECK_STORES_BRIDGE_URL=http://127.0.0.1:%s\nHEALTHCHECK_STORES_BRIDGE_TOKEN_FILE=%s\n' "$store_bridge_port" "$work/store-bridge-tokens.env" \
  >"$HOME/.config/healthcheck/settings.env"
: >"$work/store-bridge-asked"
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1 \
   && grep -q "^GET /repos/by-path?path=.* token=store-bridge-token$" "$work/store-bridge-asked" \
   && grep -q "^GET /repos/health token=store-bridge-token$" "$work/store-bridge-asked"; then
  pass "with the settings file naming the bridge, check asks repo-store at /repos/ with the service token"
else fail "check through the bridge: $(cat "$work/out") asked: $(cat "$work/store-bridge-asked")"; fi
if (cd "$work/repos/some-store" && "$gate" status) >"$work/out" 2>&1 && grep -q "fit to deploy" "$work/out"; then
  pass "status works through the bridge"
else fail "status through the bridge: $(cat "$work/out")"; fi
if (cd "$work/repos/some-store" && "$gate" record) >"$work/out" 2>&1 \
   && grep -q "^POST /repos/repos/[0-9]*/deployments token=store-bridge-token$" "$work/store-bridge-asked"; then
  pass "record writes the deploy to the ledger through the bridge"
else fail "record through the bridge: $(cat "$work/out") asked: $(cat "$work/store-bridge-asked")"; fi
echo "LLMBRIDGE_SERVICE_TOKEN=the-wrong-token" >"$work/store-bridge-tokens.env"
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1; then fail "check passed with a token the bridge refuses"
elif grep -q "repo-store at http://127.0.0.1:$store_bridge_port/repos does not answer" "$work/out"; then
  pass "a token the bridge refuses is a refusal naming where repo-store was asked"
else fail "wrong-token refusal: $(cat "$work/out")"; fi
rm -f "$work/store-bridge-tokens.env"
if (cd "$work/repos/some-store" && "$gate" check) >"$work/out" 2>&1; then fail "check passed with no token file"
elif grep -q "cannot be read" "$work/out"; then pass "a missing token file stops the gate and says so"
else fail "missing token file: $(cat "$work/out")"; fi
: >"$work/store-bridge-asked"
if (cd "$work/repos/some-store" && HEALTHCHECK_STORES_BRIDGE_URL= "$gate" check) >"$work/out" 2>&1 \
   && [ ! -s "$work/store-bridge-asked" ]; then
  pass "an empty HEALTHCHECK_STORES_BRIDGE_URL in the environment overrides the file: repo-store at REPO_STORE_URL, no bridge"
else fail "environment override: $(cat "$work/out") asked: $(cat "$work/store-bridge-asked")"; fi
rm -f "$HOME/.config/healthcheck/settings.env"
kill "$store_bridge_pid" 2>/dev/null || true

# --- record writes the commit check passed, not HEAD as record finds it -------
# Each deploy.sh here is wired with the very lines the real ones carry, and is
# untracked, so the tree stays clean. "$HOME/bin/deploy-gate" is the copy the
# install case above put in place from this gate. DEPLOY_MIDDLE stands for what
# runs between check and record: the build, and llm-bridge-server's wait of up
# to 20 minutes for sessions to go idle, during which a commit can land.
make_repo deployed-store example.com/deployed-store
deployed="$work/repos/deployed-store"
cat >"$deployed/deploy.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
( cd "$(dirname "$0")" && "$HOME/bin/deploy-gate" check )
bash -c "${DEPLOY_MIDDLE:-true}"
if [ -n "${DEPLOY_BUILT_REVISION_FILE:-}" ]; then
  ( cd "$(dirname "$0")" && DEPLOY_GATE_BUILT_REVISION="$(cat "$DEPLOY_BUILT_REVISION_FILE")" DEPLOY_GATE_BUILT_MODIFIED="${DEPLOY_BUILT_MODIFIED-false}" "$HOME/bin/deploy-gate" record )
elif [ -n "${DEPLOY_BUILT_REVISION:-}" ]; then
  ( cd "$(dirname "$0")" && DEPLOY_GATE_BUILT_REVISION="$DEPLOY_BUILT_REVISION" DEPLOY_GATE_BUILT_MODIFIED="${DEPLOY_BUILT_MODIFIED-false}" "$HOME/bin/deploy-gate" record )
else
  ( cd "$(dirname "$0")" && "$HOME/bin/deploy-gate" record )
fi
SH
cat >"$deployed/deploy-direct.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
"$HOME/bin/deploy-gate" check
bash -c "${DEPLOY_MIDDLE:-true}"
if [ -n "${DEPLOY_BUILT_REVISION_FILE:-}" ]; then
  DEPLOY_GATE_BUILT_REVISION="$(cat "$DEPLOY_BUILT_REVISION_FILE")" DEPLOY_GATE_BUILT_MODIFIED="${DEPLOY_BUILT_MODIFIED-false}" "$HOME/bin/deploy-gate" record
elif [ -n "${DEPLOY_BUILT_REVISION:-}" ]; then
  DEPLOY_GATE_BUILT_REVISION="$DEPLOY_BUILT_REVISION" DEPLOY_GATE_BUILT_MODIFIED="${DEPLOY_BUILT_MODIFIED-false}" "$HOME/bin/deploy-gate" record
else
  "$HOME/bin/deploy-gate" record
fi
SH
cat >"$deployed/record-only.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
( cd "$(dirname "$0")" && "$HOME/bin/deploy-gate" record )
SH
# land_while_waiting <message> — a DEPLOY_MIDDLE that lands a commit on main.
land_while_waiting() { echo "git -C '$deployed' commit -q --allow-empty -m '$1' && git -C '$deployed' push -q"; }
# newest_row <field> — that field of deployed-store's newest ledger row, a list one item a line.
newest_row() {
  local id
  id="$(curl -sf "$REPO_STORE_URL/by-path?path=$(python3 -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1]))' "$deployed")" \
    | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')"
  curl -sf "$REPO_STORE_URL/deployments?repo_id=$id&limit=1" | python3 -c '
import json,sys
value=json.load(sys.stdin)[0][sys.argv[1]]
print("\n".join(value) if isinstance(value,list) else value)' "$1"
}
artifact_provenance_reason="recorded with a source check, but artifact provenance or the current tree was not clean"

# A revision measured from the completed artifact wins over a newer source
# HEAD. The artifact still names the checked source, so this row is clean.
checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_MIDDLE="$(land_while_waiting "landed after the binary was built")" bash "$deployed/deploy.sh" >"$work/out" 2>&1; then
  moved_to="$(git -C "$deployed" rev-parse HEAD)"
  if [ "$moved_to" != "$checked" ] && [ "$(newest_row commit_sha)" = "$checked" ] && [ "$(newest_row on_default)" = True ] \
     && [ -z "$(newest_row refusals)" ] && [ -z "$(newest_row override_reason)" ] && ! grep -q "flagged" "$work/out"; then
    pass "the measured artifact revision keeps a post-build HEAD move out of the ledger row"
  else fail "post-build HEAD move: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi
else fail "a deploy with a measured artifact revision failed: $(cat "$work/out")"; fi

# A source commit landing before the build produces a different artifact
# revision. The ledger names that artifact and marks the mismatch.
checked="$(git -C "$deployed" rev-parse HEAD)"
built_revision_file="$work/built-revision"
if DEPLOY_BUILT_REVISION_FILE="$built_revision_file" \
   DEPLOY_MIDDLE="$(land_while_waiting "landed before the binary was built"); git -C '$deployed' rev-parse HEAD > '$built_revision_file'" \
   bash "$deployed/deploy.sh" >"$work/out" 2>&1; then
  built_revision="$(cat "$built_revision_file")"
  if [ "$built_revision" != "$checked" ] && [ "$(newest_row commit_sha)" = "$built_revision" ] \
     && newest_row refusals | grep -q "^built artifact reports ${built_revision:0:9}, but check passed ${checked:0:9}" \
     && [ "$(newest_row override_reason)" = "$artifact_provenance_reason" ]; then
    pass "a different measured artifact revision is recorded and flagged against the checked source"
  else fail "artifact/check mismatch: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi
else fail "a deploy with a mismatched artifact revision failed: $(cat "$work/out")"; fi

# Old deploy scripts still record their checked source, but never quietly
# present it as a revision measured from the built artifact.
checked="$(git -C "$deployed" rev-parse HEAD)"
if bash "$deployed/deploy.sh" >"$work/out" 2>&1 && [ "$(newest_row commit_sha)" = "$checked" ] \
   && newest_row refusals | grep -q "^built artifact's vcs.revision was not passed as DEPLOY_GATE_BUILT_REVISION" \
   && [ "$(newest_row override_reason)" = "$artifact_provenance_reason" ]; then
  pass "a missing artifact revision is loud and falls back only to the checked source"
else fail "missing artifact revision: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION=not-a-commit bash "$deployed/deploy.sh" >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] \
   && newest_row refusals | grep -q "^built artifact revision 'not-a-commit' is not a full"; then
  pass "a malformed artifact revision is loud and never becomes the ledger commit"
else fail "malformed artifact revision: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_MIDDLE="$(land_while_waiting "landed after a direct-call build")" bash "$deployed/deploy-direct.sh" >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] && [ -z "$(newest_row refusals)" ]; then
  pass "the artifact handoff also works when deploy.sh calls the gate directly"
else fail "direct-call artifact handoff: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" bash "$deployed/deploy.sh" >"$work/out" 2>&1 && [ "$(newest_row commit_sha)" = "$checked" ] \
   && [ -z "$(newest_row refusals)" ] && [ -z "$(newest_row override_reason)" ] && ! grep -q "flagged" "$work/out"; then
  pass "a matching measured artifact revision is recorded clean"
else fail "matching artifact revision: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

# vcs.modified: Go stamps true when the tree held untracked files that are not
# ignored, which check lets through. The fixture's deploy scripts are untracked,
# so check warns about them before the build.
checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_BUILT_MODIFIED=true bash "$deployed/deploy.sh" >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] \
   && newest_row refusals | grep -q "^built artifact is stamped vcs.modified=true" \
   && [ "$(newest_row override_reason)" = "$artifact_provenance_reason" ]; then
  pass "an artifact stamped vcs.modified=true flags the row"
else fail "modified artifact: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

if grep -q "untracked files that are not ignored: .*deploy.sh" "$work/out" && grep -q "stamped vcs.modified=true, and record flags its row" "$work/out"; then
  pass "check warns about untracked files before the build, and lets the deploy go ahead"
else fail "untracked warning: $(cat "$work/out")"; fi

checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_BUILT_MODIFIED="" bash "$deployed/deploy.sh" >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] \
   && newest_row refusals | grep -q "^built artifact's vcs.modified was not passed as DEPLOY_GATE_BUILT_MODIFIED"; then
  pass "a Go tree that passes a revision but no vcs.modified is flagged"
else fail "missing vcs.modified: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_BUILT_MODIFIED=yes bash "$deployed/deploy.sh" >"$work/out" 2>&1 \
   && newest_row refusals | grep -q "^built artifact vcs.modified 'yes' is neither true nor false"; then
  pass "a vcs.modified that is neither true nor false is flagged"
else fail "malformed vcs.modified: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

# A deploy with no go.mod builds no Go binary, so it has no vcs.modified to pass.
git -C "$deployed" rm -q go.mod; git -C "$deployed" commit -qm "no Go here"; git -C "$deployed" push -q
checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILT_REVISION="$checked" DEPLOY_BUILT_MODIFIED="" bash "$deployed/deploy.sh" >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] && [ -z "$(newest_row refusals)" ]; then
  pass "a tree with no go.mod may leave vcs.modified unset and still record clean"
else fail "non-Go tree without vcs.modified: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi
printf 'module example.com/deployed-store\n\ngo 1.21\n' >"$deployed/go.mod"
git -C "$deployed" add go.mod; git -C "$deployed" commit -qm "Go again"; git -C "$deployed" push -q

if bash "$deployed/record-only.sh" >"$work/out" 2>&1; then
  fail "record without a check or artifact revision was allowed"
elif grep -q "record needs DEPLOY_GATE_BUILT_REVISION" "$work/out"; then
  pass "record with neither a check nor an artifact revision refuses rather than deriving HEAD"
else fail "record without provenance: $(cat "$work/out")"; fi

# A deploy that commits its own build output ends on a commit the first check
# never saw. Its deploy.sh commits that output before it builds the binary,
# pushes, checks again, and passes the binary's revision to record. The second
# check replaces the first one's note, so the row names the commit the deploy
# ends on, which is the tip of origin/main, and carries no flag. Without the
# second check that row is flagged: the "different measured artifact revision"
# case above. DEPLOY_SKIP_PUSH leaves the build commit unpushed.
cat >"$deployed/deploy-with-build-commit.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
( cd "$(dirname "$0")" && "$HOME/bin/deploy-gate" check )
printf '%s\n' "$DEPLOY_BUILD_OUTPUT" >build-output.txt
git add build-output.txt
git diff --cached --quiet || git commit -qm "build: update the build output"
built_revision="$(git rev-parse HEAD)"
[ -n "${DEPLOY_SKIP_PUSH:-}" ] || git push -q origin HEAD
( cd "$(dirname "$0")" && "$HOME/bin/deploy-gate" check )
( cd "$(dirname "$0")" && DEPLOY_GATE_BUILT_REVISION="$built_revision" DEPLOY_GATE_BUILT_MODIFIED=false "$HOME/bin/deploy-gate" record )
SH
first_checked="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILD_OUTPUT="first build" bash "$deployed/deploy-with-build-commit.sh" >"$work/out" 2>&1; then
  ended_on="$(git -C "$deployed" rev-parse HEAD)"
  if [ "$ended_on" != "$first_checked" ] && [ "$(git -C "$deployed" log -1 --format=%s)" = "build: update the build output" ] \
     && [ "$(newest_row commit_sha)" = "$ended_on" ] && [ "$ended_on" = "$(git -C "$deployed" rev-parse origin/main)" ] \
     && [ "$(newest_row on_default)" = True ] && [ -z "$(newest_row refusals)" ] && [ -z "$(newest_row override_reason)" ] \
     && ! grep -q "flagged" "$work/out"; then
    pass "a deploy that commits its build output, pushes and checks again records the commit it ends on, clean"
  else fail "build commit with a second check: $(cat "$work/out") first check: $first_checked ended on: $ended_on row: $(newest_row commit_sha) / $(newest_row refusals)"; fi
else fail "a deploy that commits its build output and checks again failed: $(cat "$work/out")"; fi

# The same deploy with unchanged build output makes no commit, and records the
# commit both checks saw.
unchanged="$(git -C "$deployed" rev-parse HEAD)"
if DEPLOY_BUILD_OUTPUT="first build" bash "$deployed/deploy-with-build-commit.sh" >"$work/out" 2>&1 \
   && [ "$(git -C "$deployed" rev-parse HEAD)" = "$unchanged" ] && [ "$(newest_row commit_sha)" = "$unchanged" ] \
   && [ -z "$(newest_row refusals)" ] && ! grep -q "flagged" "$work/out"; then
  pass "a deploy whose build output did not change makes no commit and records the commit it checked, clean"
else fail "unchanged build output: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

# A build commit that was not pushed is on nobody's origin/main. The second
# check refuses it, so the deploy stops before its install and writes no row.
if DEPLOY_BUILD_OUTPUT="second build" DEPLOY_SKIP_PUSH=1 bash "$deployed/deploy-with-build-commit.sh" >"$work/out" 2>&1; then
  fail "a build commit that was not pushed passed the second check: $(cat "$work/out")"
elif unpushed="$(git -C "$deployed" rev-parse HEAD)" && [ "$unpushed" != "$unchanged" ] \
     && grep -q "HEAD ${unpushed:0:9} is not on origin/main" "$work/out" && [ "$(newest_row commit_sha)" = "$unchanged" ]; then
  pass "the second check refuses a build commit that was not pushed, and no row is written"
else fail "unpushed build commit: $(cat "$work/out") row: $(newest_row commit_sha)"; fi
git -C "$deployed" push -q

# Deploy A checks and waits; meanwhile a commit lands and deploy B runs whole.
# Each passes the revision of the artifact it built, so both rows are clean.
a_checked="$(git -C "$deployed" rev-parse HEAD)"
DEPLOY_BUILT_REVISION="$a_checked" DEPLOY_MIDDLE="touch '$work/a-checked'; for _ in \$(seq 1 300); do [ -e '$work/a-may-record' ] && break; sleep 0.1; done" \
  bash "$deployed/deploy.sh" >"$work/out-a" 2>&1 &
deploy_a=$!
for _ in $(seq 1 300); do [ -e "$work/a-checked" ] && break; sleep 0.1; done
git -C "$deployed" commit -q --allow-empty -m "landed while deploy A waited"; git -C "$deployed" push -q
b_checked="$(git -C "$deployed" rev-parse HEAD)"; b_row=""; b_refusals=""
if DEPLOY_BUILT_REVISION="$b_checked" bash "$deployed/deploy.sh" >"$work/out-b" 2>&1; then b_row="$(newest_row commit_sha)"; b_refusals="$(newest_row refusals)"; fi
touch "$work/a-may-record"
if wait "$deploy_a"; then a_status=0; else a_status=$?; fi
if [ "$b_row" = "$b_checked" ] && [ -z "$b_refusals" ] && [ "$a_status" -eq 0 ] && [ "$(newest_row commit_sha)" = "$a_checked" ] \
   && [ -z "$(newest_row refusals)" ]; then
  pass "two deploys of one repo at once each record their measured artifact revision"
else fail "two deploys at once: A ($a_status): $(cat "$work/out-a") B: $(cat "$work/out-b") B's row: $b_row / $b_refusals A's row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

# llm-bridge-server's deploy.sh runs itself again inside the unit detach starts,
# under run-detached, and checks, builds, waits and records there.
checked="$(git -C "$deployed" rev-parse HEAD)"
if (cd "$deployed" && DEPLOY_DETACHED=1 DEPLOY_BUILT_REVISION="$checked" DEPLOY_MIDDLE="$(land_while_waiting "landed after the detached build")" \
      "$gate" run-detached bash "$deployed/deploy.sh") >"$work/out" 2>&1 \
   && [ "$(newest_row commit_sha)" = "$checked" ] && [ -z "$(newest_row refusals)" ]; then
  pass "inside the detached unit, the artifact handoff keeps a later HEAD out of the ledger"
else fail "detached artifact handoff: $(cat "$work/out") row: $(newest_row commit_sha) / $(newest_row refusals)"; fi

# --- the report to the session that started a detached deploy -----------------
# A stand-in bridge answers /health and records each /sessions/<id>/send body.
bridge_port="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')"
echo "LLMBRIDGE_SERVICE_TOKEN=test-token" >"$work/bridge-tokens.env"
start_bridge() {
  python3 - "$bridge_port" "$work/bridge-received" >"$work/bridge.log" 2>&1 <<'PY' &
import sys
from http.server import BaseHTTPRequestHandler,HTTPServer
port,received=int(sys.argv[1]),sys.argv[2]
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200 if self.path=="/health" else 404); self.end_headers()
    def do_POST(self):
        body=self.rfile.read(int(self.headers.get("Content-Length",0)))
        if self.headers.get("X-LLM-Bridge-Service-Token")!="test-token" or not self.path.endswith("/send"):
            self.send_response(401); self.end_headers(); return
        with open(received,"ab") as f: f.write(self.path.encode()+b"\n"+body+b"\n")
        self.send_response(200); self.end_headers()
    def log_message(self,*args): pass
HTTPServer(("127.0.0.1",port),Handler).serve_forever()
PY
  bridge_pid=$!
}
run_detached_with_report() {
  (cd "$work/repos/some-store" && DEPLOY_DETACHED=1 LLM_BRIDGE_SESSION_ID=br_test \
    LLM_BRIDGE_URL="http://127.0.0.1:$bridge_port" LLM_BRIDGE_TOKEN_FILE="$work/bridge-tokens.env" \
    DEPLOY_GATE_BRIDGE_HEALTH_WAIT_SECONDS="$1" "$gate" run-detached true)
}

# The bridge comes up 4 seconds after the deploy ends: the report waits for it.
(sleep 4; start_bridge; wait) &
late_bridge_starter=$!
if run_detached_with_report 30 >"$work/out" 2>&1 \
   && grep -q "answered /health after" "$work/out" && grep -q "told session br_test" "$work/out" \
   && grep -q "/sessions/br_test/send" "$work/bridge-received" \
   && grep -q "no trustworthy checked or recorded revision" "$work/bridge-received"; then
  pass "the report waits for a bridge that is still starting, then reaches the session"
else fail "late bridge report: $(cat "$work/out")"; fi

# A detached run whose source moves after its artifact was built must report the
# revision record used, not the HEAD that exists after the command returns.
: >"$work/bridge-received"
detached_checked="$(git -C "$deployed" rev-parse HEAD)"
detached_provenance="$work/detached-report-provenance.json"
if (cd "$deployed" && DEPLOY_DETACHED=1 LLM_BRIDGE_SESSION_ID=br_test \
      LLM_BRIDGE_URL="http://127.0.0.1:$bridge_port" LLM_BRIDGE_TOKEN_FILE="$work/bridge-tokens.env" \
      DEPLOY_GATE_LOG="$work/detached-deploy.log" DEPLOY_GATE_REPORT_PROVENANCE_FILE="$detached_provenance" \
      DEPLOY_GATE_BUILT_REVISION="$detached_checked" \
      DEPLOY_MIDDLE="$(land_while_waiting "landed after the detached report artifact")" \
      "$gate" run-detached bash "$deployed/deploy.sh") >"$work/detached-deploy.log" 2>&1; then
  detached_later_head="$(git -C "$deployed" rev-parse HEAD)"
  if [ "$detached_later_head" != "$detached_checked" ] \
     && grep -q "recorded revision ${detached_checked:0:9}" "$work/bridge-received" \
     && ! grep -q "${detached_later_head:0:9}" "$work/bridge-received"; then
    pass "a detached report names its recorded revision, not a later HEAD"
  else fail "detached report revision: $(cat "$work/bridge-received")"; fi
else fail "detached deploy report: $(cat "$work/detached-deploy.log")"; fi
pkill -P "$late_bridge_starter" 2>/dev/null || true; kill "$late_bridge_starter" 2>/dev/null || true
wait "$late_bridge_starter" 2>/dev/null || true

# No bridge ever answers: the run fails and says the bridge is down.
if run_detached_with_report 3 >"$work/out" 2>&1; then fail "a deploy whose report reached no bridge exited 0"
elif grep -q "/health did not answer within 3s, so the bridge is down; session br_test is NOT told" "$work/out"; then
  pass "with the bridge down, the report gives up after the wait and says why"
else fail "bridge-down report: $(cat "$work/out")"; fi

# --- the build agent ---------------------------------------------------------
# A stand-in that writes down how it was called and exits as the case says.
cat >"$HOME/bin/build-agent" <<'SH'
#!/usr/bin/env bash
echo "$*" >>"$BUILD_AGENT_ASKED"
echo "build-agent: the stand-in's reason"
exit "$BUILD_AGENT_EXIT"
SH
chmod +x "$HOME/bin/build-agent"
deploy_with_build_agent() {
  : >"$work/build-agent-asked"; rm -f "$work/built"
  BUILD_AGENT_ASKED="$work/build-agent-asked" BUILD_AGENT_EXIT="$1" DEPLOY_BUILT_REVISION="$(git -C "$deployed" rev-parse HEAD)" \
    DEPLOY_MIDDLE="touch '$work/built'" bash "$deployed/deploy.sh" >"$work/out" 2>&1
}
if deploy_with_build_agent 0 && [ -e "$work/built" ] \
   && grep -qE "^ask -tree $deployed -commit $(git -C "$deployed" rev-parse HEAD) -run [0-9a-f-]+-[0-9]+-[0-9]+$" "$work/build-agent-asked"; then
  pass "check asks the build agent about the tree, its commit and its deploy run"
else fail "asking the build agent: $(cat "$work/build-agent-asked" "$work/out")"; fi
if deploy_with_build_agent 3; then fail "the build agent said not now and the deploy went ahead"
elif [ ! -e "$work/built" ] && grep -q "the stand-in's reason" "$work/out"; then pass "the build agent's \"not now\" stops the deploy before it builds, with its reason"
else fail "a held deploy: $(cat "$work/out")"; fi
if deploy_with_build_agent 1 && [ -e "$work/built" ] && grep -q "could not be asked" "$work/out"; then
  pass "a build agent that fails stops nothing, and check says so"
else fail "a failing build agent: $(cat "$work/out")"; fi
echo change >>"$deployed/go.mod"
if ! deploy_with_build_agent 0 && [ ! -s "$work/build-agent-asked" ]; then pass "a tree that is not fit is refused without asking the build agent"
else fail "an unfit tree and the build agent: $(cat "$work/build-agent-asked" "$work/out")"; fi
git -C "$deployed" checkout -q go.mod
rm "$HOME/bin/build-agent"

# --- two detached deploys that share one log path -----------------------------
# A stand-in sudo records where systemd-run would send the unit's output and
# starts nothing. The first run then "writes" to its file; the second detach
# must not empty it.
mkdir -p "$work/fake-bin"
cat >"$work/fake-bin/sudo" <<'SH'
#!/usr/bin/env bash
for argument in "$@"; do
  case "$argument" in --property=StandardOutput=append:*) echo "${argument#--property=StandardOutput=append:}" >>"$DETACH_TARGETS" ;; esac
  case "$argument" in --setenv=DEPLOY_GATE_BUILT_REVISION=*|--setenv=DEPLOY_GATE_BUILT_MODIFIED=*|--setenv=BUILD_AGENT_DECISION=*) echo "$argument" >>"$DETACH_CARRIED" ;; esac
done
SH
chmod +x "$work/fake-bin/sudo"
artifact_revision_to_carry="$(git -C "$deployed" rev-parse HEAD)"
detach_once() {
  (cd "$work/repos/some-store" && PATH="$work/fake-bin:$PATH" DETACH_TARGETS="$work/detach-targets" DETACH_CARRIED="$work/detach-carried" \
    DEPLOY_GATE_BUILT_REVISION="$artifact_revision_to_carry" DEPLOY_GATE_BUILT_MODIFIED=false BUILD_AGENT_DECISION=7 \
    "$gate" detach "$work/home/.cache/shared-deploy.log" -- true)
}
: >"$work/detach-targets"
: >"$work/detach-carried"
detach_once >"$work/out" 2>&1 || fail "first detach: $(cat "$work/out")"
first_log="$(sed -n 1p "$work/detach-targets")"
echo "first run still building" >>"$first_log"
detach_once >"$work/out" 2>&1 || fail "second detach: $(cat "$work/out")"
second_log="$(sed -n 2p "$work/detach-targets")"
if [ -n "$first_log" ] && [ -n "$second_log" ] && [ "$first_log" != "$second_log" ] \
   && grep -q "first run still building" "$first_log" \
   && [ "$(readlink "$work/home/.cache/shared-deploy.log")" = "$second_log" ] \
   && grep -qx -- "--setenv=DEPLOY_GATE_BUILT_REVISION=$artifact_revision_to_carry" "$work/detach-carried" \
   && grep -qx -- "--setenv=DEPLOY_GATE_BUILT_MODIFIED=false" "$work/detach-carried" \
   && grep -qx -- "--setenv=BUILD_AGENT_DECISION=7" "$work/detach-carried"; then
  pass "a detached deploy carries its artifact revision, vcs.modified and the build agent's decision, and keeps overlapping logs separate"
else fail "shared detach log: first=$first_log second=$second_log link=$(readlink "$work/home/.cache/shared-deploy.log" || true)"; fi

echo
if [ "$failures" -eq 0 ]; then echo "all pinned"; else echo "$failures failure(s)"; exit 1; fi
