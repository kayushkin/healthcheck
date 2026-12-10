#!/usr/bin/env bash
#
# repo-guard-selftest — pin the behavior of this box's repo guards against
# fixtures, without touching ~/repos.
#
# It started as a test of one sweep's repository-discovery rules and grew, one
# finding at a time, to cover both sweep scripts (repo-build-audit.sh in its
# five modes, and repo-deploy-audit.sh) and six of the seven status readers.
# session-taxonomy-status.sh has no case here, so nothing pins it. Renamed
# 2026-08-08, when the deploy cases landed and the old name named one of the two
# scripts it tests. Nothing invokes this file but a human, so the rename cost
# only this comment — see the note about that at the foot of the file.
#
# The sweep decides what a repository IS by looping over the directories under
# the repos root, and that decision had no test at all. It cost a full night of
# coverage: `git worktree add` — the workflow this box's own todos prescribe —
# leaves a sibling directory that answers `rev-parse --git-dir` like a real repo,
# so the worktree was swept as one. In smoke mode that is fatal rather than
# merely wasteful, because a worktree ships its parent's committed smoke and the
# derived port registry then sees two claims on one number. On 2026-08-01 the
# 03:30 run died in one second, all 61 smokes went unrun, and smoke-report.json
# kept the previous night's verdict.
#
# Each fixture is a throwaway git repository under a temp directory, so REPOS_DIR
# points somewhere harmless and no clone, build or smoke of a real repo happens.
#
# The two halves are equally load-bearing:
#   - a linked worktree must NOT be swept (the bug),
#   - two INDEPENDENT repos on one port must STILL abort the sweep (the check the
#     fix must not have disarmed — an "is not counted" assertion is trivially
#     satisfied by counting nothing).
#
# Usage: scripts/repo-guard-selftest.sh     (exit 0 = all pinned)
#
# ⚠️ NOTHING RUNS THIS. Measured 2026-08-08, still true 2026-08-15: no scheduler
# job invokes it, and healthcheck's config.yaml declares no check for it, while
# the six guards it
# pins all run nightly under the scheduler. So every assertion here is a claim
# that is only true on the last day somebody typed the command. Tracked as its
# own todo rather than fixed in passing, because putting it on a schedule is a
# change to the cron fleet.

set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
AUDIT="$HERE/repo-build-audit.sh"
ROOT=$(mktemp -d "${TMPDIR:-/tmp}/repo-guard-selftest.XXXXXX")
trap 'rm -rf "$ROOT"' EXIT

pass=0; fail=0

check() {  # check <name> <expected> <actual>
  if [ "$2" = "$3" ]; then
    pass=$((pass + 1)); echo "PASS  $1"
  else
    fail=$((fail + 1)); echo "FAIL  $1 — expected [$2], got [$3]"
  fi
}

# make_repo <dir> <smoke port or ->  — a minimal repo with a committed HEAD.
make_repo() {
  local dir="$1" port="$2"
  mkdir -p "$dir/scripts"
  git -C "$dir" init -q .
  git -C "$dir" config user.email selftest@localhost
  git -C "$dir" config user.name selftest
  printf 'module %s\n\ngo 1.22\n' "$(basename "$dir")" > "$dir/go.mod"
  printf '{"name":"%s","version":"1.0.0"}\n' "$(basename "$dir")" > "$dir/package.json"
  if [ "$port" != "-" ]; then
    {
      echo '#!/usr/bin/env bash'
      echo "PORT=\"\${E2E_$(basename "$dir" | tr 'a-z-' 'A-Z_')_PORT:-$port}\""
      echo 'echo smoke'
    } > "$dir/scripts/e2e-smoke.sh"
    chmod +x "$dir/scripts/e2e-smoke.sh"
  fi
  git -C "$dir" add -A
  git -C "$dir" commit -qm init
}

report_field() {  # report_field <json> <python expression over `d`>
  python3 -c "import json,sys; d=json.load(open(sys.argv[1])); print($2)" "$1" 2>/dev/null
}

# ---------------------------------------------------------------- fixture WT
# One repository plus a linked worktree of it, the shape a worker leaves behind.
WT="$ROOT/with-worktree"
mkdir -p "$WT"
make_repo "$WT/alpha" 19901
# Named so it looks nothing like a worktree: the rule under test is
# structural (git's own per-worktree vs common git dir), and a name
# heuristic on "*-workdir" would pass a fixture that spelled it that way.
git -C "$WT/alpha" worktree add -q --detach "$WT/zeta" HEAD

run_wt() {  # run_wt <mode flag or ""> <report path>
  REPOS_DIR="$WT" REPORT="$2" bash "$AUDIT" ${1:+"$1"} >"$ROOT/out.$$" 2>&1
  echo $?
}

rc=$(run_wt --smoke "$ROOT/wt-smoke.json")
check "smoke: a linked worktree does not abort the sweep" "0" "$rc"
check "smoke: the worktree is not counted as a repo" \
      "0" "$(report_field "$ROOT/wt-smoke.json" 'd["repos_total"]')"
check "smoke: the report names the skipped worktree" \
      "zeta" \
      "$(report_field "$ROOT/wt-smoke.json" 'd["worktrees"][0]["dir"]')"
check "smoke: the report names the repository it belongs to" \
      "$WT/alpha" \
      "$(report_field "$ROOT/wt-smoke.json" 'd["worktrees"][0]["repository"]')"

run_wt --elf "$ROOT/wt-elf.json" >/dev/null
check "elf: the worktree is not scanned as a second repo" \
      "1" "$(report_field "$ROOT/wt-elf.json" 'd["repos_total"]')"

# --nul walks the same directory set as --elf, so it inherits the same trap: a
# linked worktree shares the repository's HEAD, and scanning it twice would
# double every count and report one offending file as two.
run_wt --nul "$ROOT/wt-nul.json" >/dev/null
check "nul: the worktree is not scanned as a second repo" \
      "1" "$(report_field "$ROOT/wt-nul.json" 'd["repos_total"]')"

run_wt "" "$ROOT/wt-build.json" >/dev/null
check "build: the worktree is not built as a second repo" \
      "1" "$(report_field "$ROOT/wt-build.json" 'd["repos_total"]')"

run_wt --node "$ROOT/wt-node.json" >/dev/null
check "node: the worktree's package.json is not counted twice" \
      "1" "$(report_field "$ROOT/wt-node.json" 'd["packages_total"]')"

# ------------------------------------------------------------- fixture CLASH
# Two INDEPENDENT repositories claiming one port. This is what the port registry
# exists to catch, and skipping worktrees must not have weakened it.
CLASH="$ROOT/with-clash"
mkdir -p "$CLASH"
make_repo "$CLASH/alpha" 19901
make_repo "$CLASH/beta" 19901

REPOS_DIR="$CLASH" REPORT="$ROOT/clash-smoke.json" bash "$AUDIT" --smoke >"$ROOT/clash.out" 2>&1
rc=$?
check "smoke: two independent repos on one port still abort the sweep" "1" "$rc"
check "smoke: the abort names both claimants" "alpha beta" \
      "$(grep -oE 'alpha\(PORT\) beta\(PORT\)' "$ROOT/clash.out" | sed 's/(PORT)//g')"

# An abort must overwrite the report, not leave the previous verdict standing.
# The counts are what a reader trusts, so they have to read as "nothing checked".
check "smoke: an aborted sweep writes a report saying so" \
      "True" "$(report_field "$ROOT/clash-smoke.json" 'bool(d.get("aborted"))')"
check "smoke: an aborted sweep reports no repos checked" \
      "0" "$(report_field "$ROOT/clash-smoke.json" 'd["repos_total"]')"

# ...and the status script must refuse it, rather than reading zero failures as
# health. This is the assertion that connects the two files: a report nobody
# rejects is the same as no report at all.
status_out=$(REPORT="$ROOT/clash-smoke.json" bash "$HERE/repo-smoke-status.sh" 2>&1)
check "status: an aborted report fails the check" "1" "$?"
check "status: the failure names the reason, not staleness" "yes" \
      "$(case "$status_out" in *"did not run"*"same default port"*) echo yes ;; *) echo "no: $status_out" ;; esac)"

# ---------------------------------------------------------- fixture DISTINCT
# Two independent repositories on different ports: nothing to complain about.
OKDIR="$ROOT/distinct"
mkdir -p "$OKDIR"
make_repo "$OKDIR/alpha" 19901
make_repo "$OKDIR/beta" 19902

REPOS_DIR="$OKDIR" REPORT="$ROOT/ok-smoke.json" bash "$AUDIT" --smoke >/dev/null 2>&1
check "smoke: distinct ports carry no worktree entries" \
      "0" "$(report_field "$ROOT/ok-smoke.json" 'len(d["worktrees"])')"

# -------------------------------------------------------------- fixture CHECK
# The node mode's `check` stage: the package's own declared `check` script.
#
# Three packages, because the stage has three outcomes and only running all
# three proves it discriminates. A stage that runs nothing passes the "a broken
# check fails" assertion just as happily as one that runs everything, provided
# nothing else pins that a GOOD package stays green and a package with no check
# script is neither failed nor silently forgotten.
#
# Each fixture package installs with `npm ci` from a lockfile with no
# dependencies at all, so no stage here touches the network.
CHECKDIR="$ROOT/checks"
mkdir -p "$CHECKDIR"

# make_node_pkg <dir> <check script or ->
make_node_pkg() {
  local dir="$1" checkscript="$2"
  mkdir -p "$dir"
  git -C "$dir" init -q .
  git -C "$dir" config user.email selftest@localhost
  git -C "$dir" config user.name selftest
  local name; name=$(basename "$dir")
  CHECK="$checkscript" NAME="$name" python3 -c '
import json, os, sys
scripts = {"build": "node -e \"0\""}
if os.environ["CHECK"] != "-":
    scripts["check"] = os.environ["CHECK"]
pkg = {"name": os.environ["NAME"], "version": "1.0.0", "private": True,
       "scripts": scripts}
sys.stdout.write(json.dumps(pkg, indent=2) + "\n")
' > "$dir/package.json"
  # A lockfile with no packages: npm ci accepts it and installs nothing, which
  # keeps the fixture offline and fast while still exercising the real install
  # stage rather than skipping it.
  NAME="$name" python3 -c '
import json, os, sys
sys.stdout.write(json.dumps({
    "name": os.environ["NAME"], "version": "1.0.0", "lockfileVersion": 3,
    "requires": True,
    "packages": {"": {"name": os.environ["NAME"], "version": "1.0.0"}},
}, indent=2) + "\n")
' > "$dir/package-lock.json"
  git -C "$dir" add -A
  git -C "$dir" commit -qm init
}

# Prints a line the detail extractor is supposed to surface, then exits nonzero
# — the shape render-check.mjs actually fails in.
make_node_pkg "$CHECKDIR/redpkg" 'node -e "console.log(\"FAIL: render check tripped\"); process.exit(1)"'
make_node_pkg "$CHECKDIR/greenpkg" 'node -e "console.log(\"all checks pass\")"'
make_node_pkg "$CHECKDIR/nocheckpkg" -

if command -v npm >/dev/null 2>&1; then
  REPOS_DIR="$CHECKDIR" REPORT="$ROOT/check-node.json" bash "$AUDIT" --node >"$ROOT/check.out" 2>&1
  rc=$?

  check "node: a package whose declared check FAILS fails the sweep" "1" "$rc"
  check "node: the failure is attributed to the check stage, not the build" \
        "check" \
        "$(report_field "$ROOT/check-node.json" \
           '[f["stage"] for f in d["failures"] if f["repo"]=="redpkg"][0]')"
  # The detail line is the entire thing a human sees at 03:30, so pin that it
  # carries the check script's own message and not npm exit-code boilerplate.
  check "node: the detail carries the check script's own failure line" "yes" \
        "$(case "$(report_field "$ROOT/check-node.json" \
                  '[f["detail"] for f in d["failures"] if f["repo"]=="redpkg"][0]')" in
             *"FAIL: render check tripped"*) echo yes ;; *) echo no ;; esac)"
  check "node: exactly one package fails — a passing check is not collateral" \
        "1" "$(report_field "$ROOT/check-node.json" 'd["failed"]')"
  check "node: a package whose declared check PASSES stays ok" "ok" \
        "$(report_field "$ROOT/check-node.json" \
           '[r["status"] for r in d["results"] if r["repo"]=="greenpkg"][0]')"
  # Declaring no check script is not a failure — but it must not be silent
  # either, or an uncovered package reads as a covered one.
  check "node: a package with no check script is not failed for it" "ok" \
        "$(report_field "$ROOT/check-node.json" \
           '[r["status"] for r in d["results"] if r["repo"]=="nocheckpkg"][0]')"
  check "node: a package with no check script is named in without_check" \
        "nocheckpkg" \
        "$(report_field "$ROOT/check-node.json" '",".join(d["without_check"])')"
else
  echo "SKIP  node check-stage fixtures (npm is not on PATH)"
fi

# ------------------------------------------------------ fixture NESTED SIBLING
# A sibling has siblings of its own, and its install needs them. chainapp links
# chainmiddle, chainmiddle links chainleaf, and chainmiddle's `prepare` resolves
# chainleaf — the shape of bridge-ui's `prepare` (`tsc`) needing the store type
# packages. `npm ci` runs `prepare`, so chainleaf has to be in the workspace
# BEFORE chainmiddle installs. When the guard installed a sibling first and
# provisioned that sibling's siblings second, chainmiddle was OK swept as a
# package and `sibling`-red when reached through chainapp: one commit, two
# verdicts, and the red named a lockfile that was fine.
#
# The broken pair is the control, and it fails the other way. brokenmiddle's
# `prepare` exits 1 whatever is beside it, so brokenapp must STAY `sibling`-red.
# Without it, a change that stopped installing siblings at all would turn the
# chain green and read as this fix.
#
# `file:` links resolve on disk, so nothing here touches the network either.
CHAINDIR="$ROOT/chain"
mkdir -p "$CHAINDIR"

# make_linked_node_pkg <dir> <file: sibling name or -> <prepare script or ->
make_linked_node_pkg() {
  local dir="$1" sibling="$2" prepare="$3"
  mkdir -p "$dir"
  git -C "$dir" init -q .
  git -C "$dir" config user.email selftest@localhost
  git -C "$dir" config user.name selftest
  local name; name=$(basename "$dir")
  NAME="$name" SIBLING="$sibling" PREPARE="$prepare" python3 -c '
import json, os, sys
name, sibling, prepare = (os.environ[k] for k in ("NAME", "SIBLING", "PREPARE"))
scripts = {"build": "node -e \"0\""}
if prepare != "-":
    scripts["prepare"] = prepare
pkg = {"name": name, "version": "1.0.0", "private": True, "scripts": scripts}
root = {"name": name, "version": "1.0.0"}
packages = {"": root}
if sibling != "-":
    pkg["dependencies"] = root["dependencies"] = {sibling: "file:../" + sibling}
    packages["../" + sibling] = {"version": "1.0.0"}
    packages["node_modules/" + sibling] = {"resolved": "../" + sibling, "link": True}
lock = {"name": name, "version": "1.0.0", "lockfileVersion": 3, "requires": True,
        "packages": packages}
with open(os.path.join(sys.argv[1], "package.json"), "w") as handle:
    handle.write(json.dumps(pkg, indent=2) + "\n")
with open(os.path.join(sys.argv[1], "package-lock.json"), "w") as handle:
    handle.write(json.dumps(lock, indent=2) + "\n")
' "$dir"
  # The link lands in node_modules, and an untracked node_modules is what the
  # artifact stage reads as committed output gone stale.
  echo node_modules > "$dir/.gitignore"
  git -C "$dir" add -A
  git -C "$dir" commit -qm init
}

make_linked_node_pkg "$CHAINDIR/chainleaf" - -
make_linked_node_pkg "$CHAINDIR/chainmiddle" chainleaf \
  'node -e "require.resolve(\"chainleaf/package.json\")"'
make_linked_node_pkg "$CHAINDIR/chainapp" chainmiddle -
make_linked_node_pkg "$CHAINDIR/brokenmiddle" - 'node -e "process.exit(1)"'
make_linked_node_pkg "$CHAINDIR/brokenapp" brokenmiddle -

if command -v npm >/dev/null 2>&1; then
  REPOS_DIR="$CHAINDIR" REPORT="$ROOT/chain-node.json" bash "$AUDIT" --node >"$ROOT/chain.out" 2>&1

  chain_status() {  # chain_status <package> <field>
    report_field "$ROOT/chain-node.json" \
      "[r[\"$2\"] for r in d[\"results\"] if r[\"repo\"]==\"$1\"][0]"
  }
  check "node: a sibling whose prepare needs its own sibling is ok swept as a package" \
        "ok" "$(chain_status chainmiddle status)"
  check "node: the same sibling is ok reached through its consumer — its siblings are provisioned before it installs" \
        "ok" "$(chain_status chainapp status)"
  check "node: a sibling whose install fails on its own still fails its consumer" \
        "fail" "$(chain_status brokenapp status)"
  check "node: that failure is attributed to the sibling stage, not the consumer's build" \
        "sibling" "$(chain_status brokenapp stage)"
else
  echo "SKIP  node nested-sibling fixtures (npm is not on PATH)"
fi

# ------------------------------------------------------ fixture IN-REPO LINK
# Packages two folders down, and a `file:` link to a folder of the same repo —
# the shape of llm-bridge-server's ui/bridge-ui linking ../chat-core once the
# standalone bridge-ui and chat-core repos were archived on 2026-12-10.
#
# Discovery: uirepo has no package.json above ui/*, so its three packages are
# swept; monorepo has one at its root, so packages/inner is left to the root's
# own install and only `monorepo` is swept.
#
# Install: uiapp links uilib, and uilib's `prepare` resolves uileaf through
# uilib's OWN node_modules, which only uilib's own install creates. The guard
# used to skip a link into a repo it had already cloned, so uiapp's install ran
# uilib's `prepare` with uilib never installed and failed, as bridge-ui did when
# chat-core's `prepare` found no tsc.
INREPODIR="$ROOT/in-repo"
mkdir -p "$INREPODIR/uirepo" "$INREPODIR/monorepo"

# write_node_pkg <dir> <file: sibling name or -> <prepare script or ->
write_node_pkg() {
  local dir="$1" sibling="$2" prepare="$3"
  mkdir -p "$dir"
  NAME="$(basename "$dir")" SIBLING="$sibling" PREPARE="$prepare" python3 -c '
import json, os, sys
name, sibling, prepare = (os.environ[k] for k in ("NAME", "SIBLING", "PREPARE"))
scripts = {"build": "node -e \"0\""}
if prepare != "-":
    scripts["prepare"] = prepare
pkg = {"name": name, "version": "1.0.0", "private": True, "scripts": scripts}
root = {"name": name, "version": "1.0.0"}
packages = {"": root}
if sibling != "-":
    pkg["dependencies"] = root["dependencies"] = {sibling: "file:../" + sibling}
    packages["../" + sibling] = {"version": "1.0.0"}
    packages["node_modules/" + sibling] = {"resolved": "../" + sibling, "link": True}
lock = {"name": name, "version": "1.0.0", "lockfileVersion": 3, "requires": True,
        "packages": packages}
with open(os.path.join(sys.argv[1], "package.json"), "w") as handle:
    handle.write(json.dumps(pkg, indent=2) + "\n")
with open(os.path.join(sys.argv[1], "package-lock.json"), "w") as handle:
    handle.write(json.dumps(lock, indent=2) + "\n")
' "$dir"
}

commit_fixture_repo() {  # commit_fixture_repo <dir>
  git -C "$1" init -q .
  git -C "$1" config user.email selftest@localhost
  git -C "$1" config user.name selftest
  echo node_modules > "$1/.gitignore"
  git -C "$1" add -A
  git -C "$1" commit -qm init
}

write_node_pkg "$INREPODIR/uirepo/ui/uileaf" - -
write_node_pkg "$INREPODIR/uirepo/ui/uilib" uileaf 'node -e "require.resolve(\"uileaf/package.json\")"'
write_node_pkg "$INREPODIR/uirepo/ui/uiapp" uilib -
commit_fixture_repo "$INREPODIR/uirepo"
write_node_pkg "$INREPODIR/monorepo" - -
write_node_pkg "$INREPODIR/monorepo/packages/inner" - -
commit_fixture_repo "$INREPODIR/monorepo"

if command -v npm >/dev/null 2>&1; then
  REPOS_DIR="$INREPODIR" REPORT="$ROOT/in-repo-node.json" bash "$AUDIT" --node >"$ROOT/in-repo.out" 2>&1

  in_repo_status() {  # in_repo_status <package>
    report_field "$ROOT/in-repo-node.json" \
      "[r[\"status\"] for r in d[\"results\"] if r[\"repo\"]==\"$1\"][0]"
  }
  check "node: packages two folders down are swept when no package.json sits above them" \
        "monorepo,uirepo/ui/uiapp,uirepo/ui/uileaf,uirepo/ui/uilib" \
        "$(report_field "$ROOT/in-repo-node.json" '",".join(sorted(r["repo"] for r in d["results"]))')"
  check "node: a package linked from a folder of its own repo is installed before its consumer" \
        "ok" "$(in_repo_status uirepo/ui/uiapp)"
  check "node: the linked package is ok swept on its own too" \
        "ok" "$(in_repo_status uirepo/ui/uilib)"
else
  echo "SKIP  node in-repo link fixtures (npm is not on PATH)"
fi

# ------------------------------------------------------- fixture NO TOOLCHAIN
# The other abort path, and the one the script's own comments already named: a
# --node run from the scheduler's empty environment finds no npm and exits 2.
# That used to leave the previous night's report in place, so repo-node-status.sh
# went on reporting a healthy build count for a sweep that never started.
STRIPPED="$ROOT/bin"
mkdir -p "$STRIPPED"
for c in bash sh git python3 date mktemp basename dirname awk sed grep sort tr cat rm mkdir printf timeout nice; do
  real=$(command -v "$c") && ln -sf "$real" "$STRIPPED/$c"
done

PATH="$STRIPPED" MISE_BIN=/nonexistent REPOS_DIR="$OKDIR" REPORT="$ROOT/notool.json" \
  bash "$AUDIT" --node >/dev/null 2>&1
check "node: a missing toolchain writes an aborted report" \
      "True" "$(report_field "$ROOT/notool.json" 'bool(d.get("aborted"))')"
status_out=$(REPORT="$ROOT/notool.json" bash "$HERE/repo-node-status.sh" 2>&1)
check "status: a missing toolchain fails the check" "1" "$?"
check "status: the failure names the toolchain" "yes" \
      "$(case "$status_out" in *"npm is not on PATH"*) echo yes ;; *) echo "no: $status_out" ;; esac)"

# ------------------------------------------------- fixture DEPLOY NO TOOLCHAIN
# The same abort path in the OTHER sweep script. repo-deploy-audit.sh is a
# separate file with its own toolchain gate, and until 2026-08-08 that gate
# exited 2 without writing anything — so a missing go left the previous report
# on disk and repo-deploy-status.sh went on printing "ok: all 72 deployed
# artifacts match their committed HEAD" for a run that identified none of them.
# Measured against a real report before the fix: reader exit 0, green line.
#
# The two sweeps had drifted apart with nobody comparing them: the build family
# grew write_aborted_report, session-taxonomy-audit.sh grew it too, and deploy
# never did. Per-file review cannot see that; this fixture pins the parity.
#
# HOME is redirected as well as PATH because this sweep finds go by globbing
# $HOME/.local/share/mise/installs/go/*/bin directly, not through MISE_BIN.
# If a go still resolves (a host with /usr/local/go/bin), the sweep runs for
# real and writes no `aborted` — so the first check below goes red rather than
# passing vacuously.
DEPLOY_AUDIT="$HERE/repo-deploy-audit.sh"
mkdir -p "$ROOT/nohome" "$ROOT/nobin"
PATH="$STRIPPED" HOME="$ROOT/nohome" REPOS_DIR="$OKDIR" BIN_DIRS="$ROOT/nobin" \
  REPORT="$ROOT/deploy-notool.json" bash "$DEPLOY_AUDIT" >/dev/null 2>&1
check "deploy: a missing toolchain writes an aborted report" \
      "True" "$(report_field "$ROOT/deploy-notool.json" 'bool(d.get("aborted"))')"
check "deploy: the aborted report identifies no artifacts" \
      "0" "$(report_field "$ROOT/deploy-notool.json" 'd["artifacts_total"]')"
# Pinned because the reader checks mode FIRST. An aborted report stamped
# anything else is refused for its mode, the abort branch never runs, and every
# check below would pass with that branch deleted.
check "deploy: the aborted report is stamped mode=deploy, so the abort branch is reachable" \
      "deploy" "$(report_field "$ROOT/deploy-notool.json" 'd["mode"]')"

deploy_out=$(REPORT="$ROOT/deploy-notool.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
deploy_rc=$?
check "status: an aborted deploy report fails BY NAME, not as staleness" \
      "1 yes" \
      "$deploy_rc $(case "$deploy_out" in
                      *"did not run"*"go is not on PATH"*) echo yes ;;
                      *) echo "no: $deploy_out" ;;
                    esac)"

# The other direction: the SAME report with the abort key removed must fail for
# a different, named reason. Without this, the check above passes just as well
# if the reader refuses every deploy report it is ever handed, and the abort
# branch would be proving nothing about aborts.
python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
d.pop("aborted")
json.dump(d, open(sys.argv[2], "w"), indent=2)
' "$ROOT/deploy-notool.json" "$ROOT/deploy-noabort.json"
noabort_out=$(REPORT="$ROOT/deploy-noabort.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
noabort_rc=$?
check "status: with the abort key gone the same report fails for another reason — the branch is what catches it" \
      "1 yes" \
      "$noabort_rc $(case "$noabort_out" in
                       *"did not run"*) echo "no: $noabort_out" ;;
                       *"identified 0 deployed artifacts"*) echo yes ;;
                       *) echo "no: $noabort_out" ;;
                     esac)"

# --------------------------------------------------- fixture PARKED CHECKOUT
# The 2026-08-31 llm-bridge-claudecode shape: a main clone left checked out on
# a side branch that is missing commits from main, long enough that nobody is
# plausibly mid-task. A hand build from that tree ships a regression, and one
# did — the deploy sweep now reports the clone itself as `parked-stale` before
# anything is built from it.
#
# Two repos, because the check has a boundary and only straddling it proves the
# gate discriminates rather than firing on every non-default checkout:
#   parked   — side branch CONTAINS all of main (nothing missing). Reported,
#              never failed: it is a landmine only once main moves.
#   parked-stale — side branch is MISSING a main commit and the last commit is
#              older than the grace window. This is the failure.
PARKDIR="$ROOT/parked"
mkdir -p "$PARKDIR"
OLD_DATE="2020-01-01T00:00:00Z"

make_repo "$PARKDIR/gamma" -
git -C "$PARKDIR/gamma" branch -m main 2>/dev/null || true
git -C "$PARKDIR/gamma" checkout -qb side
GIT_AUTHOR_DATE="$OLD_DATE" GIT_COMMITTER_DATE="$OLD_DATE" \
  git -C "$PARKDIR/gamma" commit -qm "side work" --allow-empty
git -C "$PARKDIR/gamma" checkout -q main
git -C "$PARKDIR/gamma" commit -qm "landed on main after the fork" --allow-empty
git -C "$PARKDIR/gamma" checkout -q side   # parked, missing 1, dated 2020

make_repo "$PARKDIR/delta" -
git -C "$PARKDIR/delta" branch -m main 2>/dev/null || true
git -C "$PARKDIR/delta" checkout -qb side
GIT_AUTHOR_DATE="$OLD_DATE" GIT_COMMITTER_DATE="$OLD_DATE" \
  git -C "$PARKDIR/delta" commit -qm "side work containing all of main" --allow-empty
# left parked on side: ahead of main, missing nothing

mkdir -p "$ROOT/parked-nobin"
REPOS_DIR="$PARKDIR" BIN_DIRS="$ROOT/parked-nobin" \
  REPORT="$ROOT/deploy-parked.json" bash "$DEPLOY_AUDIT" >/dev/null 2>&1
check "parked: a clone missing a main commit past the grace window is parked-stale" \
      "parked-stale" \
      "$(report_field "$ROOT/deploy-parked.json" '[p["status"] for p in d["parked_checkouts"] if p["repo"]=="gamma"][0]')"
check "parked: it counts as a failure" \
      "1" "$(report_field "$ROOT/deploy-parked.json" 'd["parked_failures"]')"
check "parked: the row states how many default-branch commits the tree is missing" \
      "1" "$(report_field "$ROOT/deploy-parked.json" '[p["missing_from_default"] for p in d["parked_checkouts"] if p["repo"]=="gamma"][0]')"
check "parked: a side branch containing all of main is reported, never failed" \
      "parked" \
      "$(report_field "$ROOT/deploy-parked.json" '[p["status"] for p in d["parked_checkouts"] if p["repo"]=="delta"][0]')"

# The reader names the finding. The fixture report identifies zero artifacts —
# BIN_DIRS was empty — and the reader rightly refuses such a report before it
# ever reads parked_checkouts, so the artifact counts are doctored to a
# self-consistent minimum first. Doctoring is confined to the coverage triple;
# the parked rows under test pass through untouched.
python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
d["artifacts_total"] = 1
d["executables_scanned"] = 1
d["skipped_not_go"] = []
json.dump(d, open(sys.argv[2], "w"), indent=2)
' "$ROOT/deploy-parked.json" "$ROOT/deploy-parked-readable.json"
parked_out=$(REPORT="$ROOT/deploy-parked-readable.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
parked_rc=$?
check "status: a parked-stale clone fails BY NAME, with the repo and the missing count" \
      "1 yes" \
      "$parked_rc $(case "$parked_out" in
                      *"parked on a side branch"*"gamma (on side, missing 1 from main)"*) echo yes ;;
                      *) echo "no: $parked_out" ;;
                    esac)"

# ------------------------------------------------------------ fixture --only
# --only writes the SAME report path as a full sweep, so a filtered run used to
# be indistinguishable from a fleet one: `--only healthcheck` left repos_total=1,
# ok=1, failed=0 behind and every status reader called that a green fleet. It is
# the staleness bug wearing different clothes — a sweep that covered almost
# nothing looking exactly like one that passed — so it is refused the same way.
REPOS_DIR="$OKDIR" REPORT="$ROOT/only-build.json" bash "$AUDIT" --only alpha >/dev/null 2>&1
check "only: a filtered sweep records its filter in the report" \
      "alpha" "$(report_field "$ROOT/only-build.json" 'd["only"]')"
check "only: the filter really did narrow the sweep" \
      "1" "$(report_field "$ROOT/only-build.json" 'd["repos_total"]')"
only_out=$(REPORT="$ROOT/only-build.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
only_rc=$?
# Exit code and reason are pinned TOGETHER, deliberately. A bare exit-1 assertion
# proves nothing here: the alpha fixture also fails go vet, so this reader exits 1
# whether or not it noticed the filter. The first draft of this check did exactly
# that and went on passing with the refusal deleted.
check "status: a filtered report is refused BY NAME, not read as the fleet verdict" \
      "1 yes" \
      "$only_rc $(case "$only_out" in *"--only alpha"*) echo yes ;; *) echo "no: $only_out" ;; esac)"
# The other direction, so the check above cannot pass by refusing everything: an
# unfiltered sweep records only="" and is still read normally.
#
# Asserted as repr(d.get(...)) rather than d["only"], because report_field sends
# its own errors to /dev/null: a plain d["only"] on a report MISSING the key
# prints nothing, which compares equal to the empty string this is trying to
# prove is present. The first draft of this check passed that way and proved
# nothing.
check "only: a full sweep records an empty filter, and records it" \
      "''" "$(report_field "$ROOT/ok-smoke.json" 'repr(d.get("only", "ABSENT"))')"

# ------------------------------------------------------------- fixture MODE
# Each status reader picks its report by PATH. The sweep picks its mode from a
# flag and its path from REPORT=, independently, so the pairing can be wrong —
# and writing to your own REPORT= path is exactly what the --only finding above
# tells you to do when running a guard by hand. The five modes name their counts
# alike (repos_total, ok, failed, unguarded), so a mismatched pair did not error,
# it went GREEN over a run that measured something else: fed the elf report, the
# build reader announced "78/81 repos build from a clean clone of HEAD" for a
# sweep that compiled nothing. The elf reader fails the other way and names an
# innocent repo as carrying a committed binary.
#
# A full unfiltered build report, deliberately NOT only-build.json: that one
# carries only=alpha, so every reader refuses it for the FILTER and these checks
# would pass with the mode refusal deleted.
REPOS_DIR="$OKDIR" REPORT="$ROOT/ok-build.json" bash "$AUDIT" >/dev/null 2>&1
check "mode: a build sweep stamps its mode" \
      "build" "$(report_field "$ROOT/ok-build.json" 'd["mode"]')"
check "mode: the cross-feed fixture carries no filter, so only the mode can refuse it" \
      "''" "$(report_field "$ROOT/ok-build.json" 'repr(d.get("only", "ABSENT"))')"

# Exit code and reason are pinned TOGETHER for the same reason the --only checks
# are: these fixtures make several readers exit 1 on their own merits, so a bare
# exit-1 assertion would pass with the refusal deleted.
for reader_mode in "repo-node-status.sh:node:ok-build.json" \
                   "repo-deploy-status.sh:deploy:ok-build.json" \
                   "repo-build-audit-status.sh:build:ok-smoke.json" \
                   "repo-elf-status.sh:elf:ok-build.json"; do
  reader="${reader_mode%%:*}"; rest="${reader_mode#*:}"
  want="${rest%%:*}"; fixture="${rest#*:}"
  mode_out=$(REPORT="$ROOT/$fixture" bash "$HERE/$reader" 2>&1)
  mode_rc=$?
  check "mode: $reader refuses $fixture BY NAME instead of reading it as its own verdict" \
        "1 yes" \
        "$mode_rc $(case "$mode_out" in *"is not a"*"$want report"*) echo yes ;; *) echo "no: $mode_out" ;; esac)"
done

# The other direction, so the four checks above cannot pass by refusing
# everything. Asserted on the ABSENCE of the refusal rather than on exit 0,
# because the alpha fixture fails go vet and this reader exits 1 on its merits.
same_out=$(REPORT="$ROOT/ok-build.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
check "mode: a correctly paired report is NOT refused for its mode" \
      "no" \
      "$(case "$same_out" in *"is not a --build report"*) echo "yes: $same_out" ;; *) echo no ;; esac)"

# ---------------------------------------------------------- fixture COVERAGE
# What the sweep EXCLUDED, and whether the report says so.
#
# `repos_total` is not the number of directories the sweep looked at — it is
# what survived the filters. On the real box: 81 directories, --build judges 71,
# --smoke judges 61. Until 2026-08-08 the 10 and the 20 left no trace anywhere
# in the report, while every other exclusion in the same script was announced by
# name (worktrees, unguarded, no_smoke, without_check). Those two were the
# biggest and the only silent ones.
#
# It matters because coverage shrinks in the direction that looks healthy. A repo
# that loses its go.mod, or whose only `package main` moves somewhere uncommitted,
# just leaves the denominator — and `ok: N/N` prints exactly as before with a
# smaller N. There is no red state to notice.
#
# Four directories, one per route out of the sweep, so the identity below has
# something in every term instead of being satisfied by zeros.
COV="$ROOT/coverage"
mkdir -p "$COV"

# make_cov_repo <dir> <go.mod yes|no> <package main yes|no> <smoke port or ->
make_cov_repo() {
  local dir="$1" gomod="$2" main="$3" port="$4" base
  base="$(basename "$dir")"
  mkdir -p "$dir/scripts"
  git -C "$dir" init -q .
  git -C "$dir" config user.email selftest@localhost
  git -C "$dir" config user.name selftest
  [ "$gomod" = yes ] && printf 'module %s\n\ngo 1.22\n' "$base" > "$dir/go.mod"
  if [ "$main" = yes ]; then
    printf 'package main\n\nfunc main() {}\n' > "$dir/main.go"
  else
    printf 'package lib\n' > "$dir/lib.go"
  fi
  if [ "$port" != "-" ]; then
    {
      echo '#!/usr/bin/env bash'
      echo "PORT=\"\${E2E_$(echo "$base" | tr 'a-z-' 'A-Z_')_PORT:-$port}\""
      echo 'echo smoke'
    } > "$dir/scripts/e2e-smoke.sh"
    chmod +x "$dir/scripts/e2e-smoke.sh"
  fi
  git -C "$dir" add -A
  git -C "$dir" commit -qm init
}

make_cov_repo "$COV/covmain" yes yes 19921   # judged by build AND smoke
make_cov_repo "$COV/covlib"  yes no  -       # go.mod, no main -> smoke excludes it
make_cov_repo "$COV/covnongo" no no  -       # no go.mod       -> build+smoke exclude it
git -C "$COV/covmain" worktree add -q --detach "$COV/covwt" HEAD

# identity <report> — directories_scanned minus everything the report accounts
# for. Zero means every directory left by a route the report names.
identity() {
  report_field "$1" \
    'd["directories_scanned"] - (d["repos_total"] + len(d["worktrees"])
     + len(d.get("without_go_mod") or []) + len(d.get("without_main_package") or [])
     + len(d.get("without_servicesettings") or [])
     + d["skipped_by_only"])'
}

REPOS_DIR="$COV" REPORT="$ROOT/cov-build.json" bash "$AUDIT" >/dev/null 2>&1
REPOS_DIR="$COV" REPORT="$ROOT/cov-smoke.json" bash "$AUDIT" --smoke >/dev/null 2>&1
REPOS_DIR="$COV" REPORT="$ROOT/cov-elf.json"   bash "$AUDIT" --elf   >/dev/null 2>&1

check "coverage: build counts every directory under the root, not just the judged ones" \
      "4" "$(report_field "$ROOT/cov-build.json" 'd["directories_scanned"]')"
check "coverage: build judges only the Go repositories" \
      "2" "$(report_field "$ROOT/cov-build.json" 'd["repos_total"]')"
# The assertion the whole section exists for. Naming it is what separates "this
# directory is out of scope" from "this directory silently stopped being covered",
# and the two are indistinguishable from repos_total alone.
check "coverage: build NAMES the directory it excluded for having no go.mod" \
      "covnongo" \
      "$(report_field "$ROOT/cov-build.json" '",".join(d["without_go_mod"])')"
check "coverage: the build accounting closes" "0" "$(identity "$ROOT/cov-build.json")"

check "coverage: smoke judges only repositories that ship a main package" \
      "1" "$(report_field "$ROOT/cov-smoke.json" 'd["repos_total"]')"
check "coverage: smoke NAMES the Go repository it excluded for shipping no main package" \
      "covlib" \
      "$(report_field "$ROOT/cov-smoke.json" '",".join(d["without_main_package"])')"
check "coverage: smoke still names the non-Go directory too" \
      "covnongo" \
      "$(report_field "$ROOT/cov-smoke.json" '",".join(d["without_go_mod"])')"
check "coverage: the smoke accounting closes" "0" "$(identity "$ROOT/cov-smoke.json")"

# elf filters on nothing but worktrees, so its denominator IS the directory
# count. Pinned because it is the one mode where the two numbers should agree,
# and an accounting bug that made every mode agree would otherwise look right.
check "coverage: elf judges every directory, so its two counts agree" \
      "3 4" \
      "$(report_field "$ROOT/cov-elf.json" 'str(d["repos_total"]) + " " + str(d["directories_scanned"])')"
check "coverage: the elf accounting closes" "0" "$(identity "$ROOT/cov-elf.json")"

# --nul filters on worktrees alone, exactly as --elf does, so its denominator is
# the directory count too. Pinned separately rather than assumed from the elf
# pair: they are two sweeps, and a filter added to one and not the other is
# precisely the kind of drift the identity exists to surface.
REPOS_DIR="$COV" REPORT="$ROOT/cov-nul.json" bash "$AUDIT" --nul >/dev/null 2>&1
check "coverage: nul judges every directory, so its two counts agree" \
      "3 4" \
      "$(report_field "$ROOT/cov-nul.json" 'str(d["repos_total"]) + " " + str(d["directories_scanned"])')"
check "coverage: the nul accounting closes" "0" "$(identity "$ROOT/cov-nul.json")"

# ----------------------------------------------------------------- fixture REFS
# WHICH SOURCE the sweep compiled.
#
# `git clone --local` checks out the source repository's currently checked-out
# branch, so a repo parked on a feature branch is the code this guard builds and
# calls a clean clone of HEAD. That cost a real two-day miss (llm-bridge-server
# against llm-bridge, 2026-08-12), and nothing in the report said which ref any
# clone had resolved to.
#
# Four repositories, because the record has to DISCRIMINATE and three of these
# are the ways a naive version of it goes wrong:
#
#   refmain      on its trunk                     -> on_default yes
#   refbranch    on a branch with its OWN commit   -> on_default no
#   refsame      on a branch AT the trunk commit   -> on_default yes  <- negative control
#   refconsumer  replaces ../refbranch             -> the sibling is recorded at all
#
# `refsame` is the arm that matters most. Comparing BRANCH NAMES would mark it
# diverged, and it is not: the commit it builds is the trunk's commit, so there
# is nothing wrong with that repo and reporting one would be crying wolf. Any
# rewrite that compares names instead of commits fails here and only here.
#
# `refconsumer` pins the other half: a replace-sibling is cloned and installed
# but never built, so it appears NOWHERE else in the report. If the ref list did
# not cover siblings it would miss the exact shape that produced the original
# defect.
REFS="$ROOT/refs"
mkdir -p "$REFS"
# These four have to BUILD, unlike the fixtures above. The section asserts that a
# diverged clone is recorded and still not failed, and that assertion is worth
# nothing against repos that were failing anyway for an unrelated reason.
make_ref_repo() {  # make_ref_repo <dir>
  make_repo "$1" -
  printf 'package %s\n' "$(basename "$1")" > "$1/doc.go"
  git -C "$1" add -A
  git -C "$1" commit -qm "a package that compiles"
}
make_ref_repo "$REFS/refmain"
make_ref_repo "$REFS/refbranch"
make_ref_repo "$REFS/refsame"
make_ref_repo "$REFS/refconsumer"

# refbranch: a feature branch carrying a commit the trunk does not have.
git -C "$REFS/refbranch" checkout -q -b feature/not-the-trunk
printf 'package refbranch\n\n// Only on the branch, so the branch commit differs from the trunk commit.\nconst OnlyOnTheBranch = true\n' > "$REFS/refbranch/branch_only.go"
git -C "$REFS/refbranch" add -A
git -C "$REFS/refbranch" commit -qm "a commit that exists only on the branch"

# refsame: a feature branch that has not diverged. Same commit as the trunk.
git -C "$REFS/refsame" checkout -q -b feature/no-divergence

# refconsumer: replaces ../refbranch, so the sweep must provision refbranch as a
# sibling and record ITS ref too.
python3 - "$REFS/refconsumer/go.mod" <<'PY'
import sys
p = sys.argv[1]
open(p, "w").write(
    "module refconsumer\n\ngo 1.22\n\nrequire refbranch v0.0.0\n\nreplace refbranch => ../refbranch\n"
)
PY
git -C "$REFS/refconsumer" add -A
git -C "$REFS/refconsumer" commit -qm "replace the sibling"

REPOS_DIR="$REFS" REPORT="$ROOT/refs-build.json" bash "$AUDIT" >"$ROOT/refs.out" 2>&1

ref_field() {  # ref_field <repo> <key>
  report_field "$ROOT/refs-build.json" \
    "([r for r in d['resolved_refs'] if r['repo'] == '$1'] or [{}])[0].get('$2', 'MISSING')"
}

check "refs: a repo on its trunk is recorded as on its trunk" \
      "yes" "$(ref_field refmain on_default)"
check "refs: a repo on a DIVERGED branch is recorded as off its trunk" \
      "no" "$(ref_field refbranch on_default)"
check "refs: the branch NAME that was actually built is recorded, not inferred" \
      "feature/not-the-trunk" "$(ref_field refbranch branch)"
# The negative control. A name comparison passes every check above and fails this.
check "refs: a branch sitting AT the trunk commit is NOT reported as diverged" \
      "yes" "$(ref_field refsame on_default)"
check "refs: the trunk it compared against is named, so the verdict can be checked" \
      "main" "$(ref_field refmain default_branch)"
# The sibling half: refbranch is provisioned for refconsumer and built for
# itself, so it must appear exactly ONCE however many consumers reach it.
check "refs: a replace-sibling is recorded even though nothing ever builds it" \
      "1" "$(report_field "$ROOT/refs-build.json" 'len([r for r in d["resolved_refs"] if r["repo"] == "refbranch"])')"
check "refs: the off-trunk count is the number of diverged clones, not of branches" \
      "1" "$(report_field "$ROOT/refs-build.json" 'd["resolved_off_default"]')"
check "refs: every repository the sweep materialised has a row" \
      "refbranch,refconsumer,refmain,refsame" \
      "$(report_field "$ROOT/refs-build.json" '",".join(sorted(r["repo"] for r in d["resolved_refs"]))')"
# Recording must not become judging: this fixture has a diverged clone and the
# sweep must still be free to call the fleet green. Pinning it here is what stops
# a later pass quietly turning the record into a red guard, which is the decision
# this change deliberately left to the user.
check "refs: an off-trunk clone is recorded and NOT failed" \
      "0" "$(report_field "$ROOT/refs-build.json" 'd["failed"]')"
# The line a human reads at 03:00 has to carry it too, or the report key is a
# fact nobody meets when they need it.
check "refs: the closing summary says the sweep did not build those trunks" \
      "yes" \
      "$(case "$(cat "$ROOT/refs.out")" in *"resolved to a NON-DEFAULT branch"*) echo yes ;; *) echo no ;; esac)"

# The reader half. The report key is worth nothing if the one line healthcheck
# polls every 60s still says "builds from a clean clone of HEAD" unqualified --
# that sentence is the whole defect. And it must still exit 0: recording is not
# judging, and an off-trunk clone reddening this reader would be the decision
# this change deliberately left open.
refs_status_out=$(REPORT="$ROOT/refs-build.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
refs_status_rc=$?
check "refs: the status reader NAMES the repo whose trunk was not built" \
      "yes" \
      "$(case "$refs_status_out" in *"BUILT OFF-TRUNK"*"refbranch"*) echo yes ;; *) echo "no: $refs_status_out" ;; esac)"
check "refs: an off-trunk clone does not redden the status reader" \
      "0" "$refs_status_rc"
# A sweep predating the key must not be reported as a fleet on its trunk: that
# would invent the measurement this whole change exists to stop inventing.
python3 -c '
import json, sys
d = json.load(open(sys.argv[1]))
d.pop("resolved_refs", None)
d.pop("resolved_off_default", None)
json.dump(d, open(sys.argv[2], "w"))
' "$ROOT/refs-build.json" "$ROOT/refs-legacy.json"
check "refs: a report with no ref provenance says so rather than implying a clean trunk" \
      "yes" \
      "$(case "$(REPORT="$ROOT/refs-legacy.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)" in
           *"ref provenance not recorded"*) echo yes ;; *) echo no ;; esac)"

# --only is the fourth route out of the sweep, and it has to be counted for the
# identity to be an invariant rather than a property of full sweeps only. If it
# were not, the reader could not tell a filtered sweep from a broken one — it
# would have to rely on the `only` refusal alone, which is a different check.
REPOS_DIR="$COV" REPORT="$ROOT/cov-only.json" bash "$AUDIT" --only covmain >/dev/null 2>&1
check "coverage: a filtered sweep counts what the filter excluded" \
      "2" "$(report_field "$ROOT/cov-only.json" 'd["skipped_by_only"]')"
check "coverage: the accounting closes for a filtered sweep too" \
      "0" "$(identity "$ROOT/cov-only.json")"

# --- and now the reader half: an unreconcilable report must be refused. ---
#
# Two separate refusals, sabotage-verified separately, because they fail for
# different reasons and one does not imply the other: a report can carry the
# accounting keys and still not add up.
python3 - "$ROOT/cov-build.json" "$ROOT/cov-nokeys.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
del d["directories_scanned"]
json.dump(d, open(sys.argv[2], "w"))
PY
nokeys_out=$(REPORT="$ROOT/cov-nokeys.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
nokeys_rc=$?
check "coverage: the reader refuses a report with no coverage accounting at all" \
      "1 yes" \
      "$nokeys_rc $(case "$nokeys_out" in *"no coverage accounting"*) echo yes ;; *) echo "no: $nokeys_out" ;; esac)"

# Drop the excluded directory from the list while leaving the count alone: the
# exact shape of a sweep that grew a new way to skip something and did not
# record it. Every other field stays self-consistent, which is why nothing else
# in the reader catches it.
python3 - "$ROOT/cov-build.json" "$ROOT/cov-unbalanced.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
d["without_go_mod"] = []
json.dump(d, open(sys.argv[2], "w"))
PY
unbal_out=$(REPORT="$ROOT/cov-unbalanced.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
unbal_rc=$?
check "coverage: the reader refuses a report whose coverage does not reconcile" \
      "1 yes" \
      "$unbal_rc $(case "$unbal_out" in *"does not reconcile"*) echo yes ;; *) echo "no: $unbal_out" ;; esac)"

# And the converse, which is the assertion that keeps the two above honest: a
# report that DOES reconcile must still pass. A refusal that fires on everything
# is not a check, and both refusals above are satisfied by a reader that exits 1
# unconditionally.
good_out=$(REPORT="$ROOT/cov-build.json" bash "$HERE/repo-build-audit-status.sh" 2>&1)
good_rc=$?
check "coverage: a reconciling report is still accepted" \
      "0 yes" \
      "$good_rc $(case "$good_out" in ok:*) echo yes ;; *) echo "no: $good_out" ;; esac)"
# The coverage figure has to reach the line a human reads. The identity proves
# the numbers add up; it cannot tell that 71 was 72 last night, and only the
# printed pair makes that visible.
check "coverage: the reader prints the excluded directories, not just the judged ones" \
      "yes" \
      "$(case "$good_out" in *"2 of 4 directories"*) echo yes ;; *) echo "no: $good_out" ;; esac)"

# ----------------------------------------------- fixture DEPLOY COVERAGE
# The same accounting question asked of the OTHER sweep, which had no answer at
# all. repo-deploy-audit.sh has its own denominator — executables considered —
# and until 2026-08-08 it published only the numerator: `artifacts_total: 76`
# while 18 executables left through the `not a Go binary` hatch with no record
# anywhere in the report. The reader turned that into "all 76 deployed artifacts
# match their committed HEAD", which is a coverage claim it had no basis for.
#
# The category claim the hatch makes is TRUE: the entries really are shell
# scripts, symlinks to .py and third-party python, not Go. No count is written
# here — the block below explains at length why an absolute count of this
# population is flaky by construction, and that applies to prose as much as to an
# assertion. Read the size off `skipped_not_go` in the report instead.
#
# This is NOT a wrong comment being corrected, and the distinction matters for
# whoever reads this next: the defect is that a Go artifact which ever stopped
# emitting buildinfo would join them and leave the gate with no evidence it had
# gone. That is not hypothetical here.
# ~/bin/kayushkin-server, the binary serving the live site, sat in exactly this
# blind spot for the whole life of the script while every guard on the box stayed
# green; `no-module` is the branch that had to be added for it.
#
# ⚠️ ABSOLUTE COUNTS ARE DELIBERATELY NOT ASSERTED BELOW. This sweep builds its
# candidate list from BIN_DIRS *plus* the exe of every running process, so the
# denominator genuinely moves between two runs seconds apart — measured 93 then
# 94 on this box, the difference being a transient `sleep`. A check pinning an
# absolute number here would be flaky by construction. What is deterministic is
# the IDENTITY and the MEMBERSHIP, so that is what these checks pin.
#
# Sabotage results, each mechanism deleted separately (per the rule that one
# sabotage reddening everything proves less than several reddening different
# things). All four produce distinct signatures:
#
#   sweep: drop `skipped_not_go+=`      -> 41 scanned vs 34 compared, "0 named as not-Go"
#   sweep: drop the scanned counter     -> "0 executables scanned" vs 41 accounted
#   reader: drop the reconciliation     -> unbalanced report prints ok AND EXITS 0
#   reader: drop the missing-key branch -> still red, but as a raw KeyError traceback
#
# That third one is the refusal that changes a verdict. The fourth buys a legible
# sentence and nothing more, and it says so in its own comment in the reader —
# recorded here too so that disproving the overclaim never reads as clearance to
# delete it.
DEPLOY_GO=""
for dcov_candidate in /usr/local/go/bin "$HOME/.local/share/mise/installs/go"/*/bin; do
  [ -x "$dcov_candidate/go" ] && { DEPLOY_GO="$dcov_candidate"; break; }
done

if [ -n "$DEPLOY_GO" ]; then
  DCOV="$ROOT/deploycov"
  mkdir -p "$DCOV/bin" "$DCOV/repos"
  make_cov_repo "$DCOV/repos/dcovmain" yes yes -
  # A REAL Go binary, built rather than faked, because the whole filter under
  # test is `go version -m` reading buildinfo out of it. A stub file would be
  # classified non-Go and the fixture would assert nothing.
  ( PATH="$DEPLOY_GO:$PATH"; cd "$DCOV/repos/dcovmain" && go build -o "$DCOV/bin/dcovgo" . ) >/dev/null 2>&1
  printf '#!/bin/sh\necho not go\n' > "$DCOV/bin/dcovscript.sh"
  printf '#!/usr/bin/env python3\nprint("x")\n' > "$DCOV/bin/dcovpython"
  chmod +x "$DCOV/bin/dcovscript.sh" "$DCOV/bin/dcovpython"

  REPOS_DIR="$DCOV/repos" BIN_DIRS="$DCOV/bin" REPORT="$ROOT/dcov.json" \
    bash "$DEPLOY_AUDIT" >/dev/null 2>&1

  # Naming is the assertion the section exists for. It is what separates "this
  # executable is out of scope" from "this executable silently stopped being
  # covered", and artifacts_total alone cannot tell the two apart.
  check "deploy coverage: the sweep NAMES both non-Go executables it excluded" \
        "dcovpython,dcovscript.sh" \
        "$(report_field "$ROOT/dcov.json" '",".join(sorted(p.rsplit("/", 1)[-1] for p in d["skipped_not_go"] if "/deploycov/" in p))')"
  # The converse, so the check above cannot pass by skipping everything: the Go
  # binary sitting in the SAME directory was compared. Without this pair, a sweep
  # that classified all three as non-Go would satisfy the naming check and the
  # identity at once.
  check "deploy coverage: the Go binary beside them was compared, not skipped" \
        "True" \
        "$(report_field "$ROOT/dcov.json" 'any("dcovgo" in a["artifact"] for a in d["artifacts"])')"
  check "deploy coverage: the accounting closes" \
        "0" \
        "$(report_field "$ROOT/dcov.json" 'd["executables_scanned"] - (d["artifacts_total"] + len(d["skipped_not_go"]))')"

  # --- the reader half. Same two refusals as the build family, same reasoning. ---
  #
  # Derived from the real sweep above rather than hand-written, so the fixture
  # reconciles for the same reason a live report does. stale_running and stale_wip
  # are cleared because this box genuinely has drifted binaries running: without
  # that the reader exits 1 on its own merits and the ok-path checks below would
  # pass with every refusal deleted.
  python3 - "$ROOT/dcov.json" "$ROOT/dcov-good.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
d["stale_running"] = []
d["stale_wip"] = []
json.dump(d, open(sys.argv[2], "w"))
PY
  dcov_good_out=$(REPORT="$ROOT/dcov-good.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
  dcov_good_rc=$?
  check "deploy coverage: a reconciling report is still accepted" \
        "0 yes" \
        "$dcov_good_rc $(case "$dcov_good_out" in ok:*) echo yes ;; *) echo "no: $dcov_good_out" ;; esac)"
  # The figure has to reach the line a human reads. The identity proves the
  # numbers add up; it cannot tell that 76 was 77 last night.
  check "deploy coverage: the reader prints what was scanned, not only what was compared" \
        "yes" \
        "$(case "$dcov_good_out" in *"executables scanned are Go binaries"*) echo yes ;; *) echo "no: $dcov_good_out" ;; esac)"

  python3 - "$ROOT/dcov-good.json" "$ROOT/dcov-nokeys.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
del d["executables_scanned"]
json.dump(d, open(sys.argv[2], "w"))
PY
  dcov_nokeys_out=$(REPORT="$ROOT/dcov-nokeys.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
  dcov_nokeys_rc=$?
  check "deploy coverage: the reader refuses a report with no coverage accounting at all" \
        "1 yes" \
        "$dcov_nokeys_rc $(case "$dcov_nokeys_out" in *"no coverage accounting"*) echo yes ;; *) echo "no: $dcov_nokeys_out" ;; esac)"

  # Drop the excluded list while leaving the scanned count alone: the exact shape
  # of a sweep that grew a new way to skip something and did not record it. Every
  # other field stays self-consistent, which is why nothing else in the reader
  # catches it.
  python3 - "$ROOT/dcov-good.json" "$ROOT/dcov-unbalanced.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
d["skipped_not_go"] = []
json.dump(d, open(sys.argv[2], "w"))
PY
  dcov_unbal_out=$(REPORT="$ROOT/dcov-unbalanced.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
  dcov_unbal_rc=$?
  check "deploy coverage: the reader refuses a report whose coverage does not reconcile" \
        "1 yes" \
        "$dcov_unbal_rc $(case "$dcov_unbal_out" in *"does not reconcile"*) echo yes ;; *) echo "no: $dcov_unbal_out" ;; esac)"
else
  echo "SKIP  deploy coverage fixture (no go toolchain)"
fi

# --------------------------------------------- fixture DEPLOY STATUS BRANCHES
# The deploy sweep sorts every Go artifact into one of seven statuses:
#
#     ok · behind · stale · unmapped · orphan-rev · no-vcs · no-module
#
# and until now not one of them had a case. That table is the entire opinion
# this guard holds — it is what decides whether the binaries actually serving
# traffic match committed source — and the reason it matters is on the record:
# `no-module` had to be ADDED because the empty-buildinfo path was silently
# mis-routing ~/bin/kayushkin-server, the binary serving the live site, for the
# whole life of the script. No test would have caught that, and no test would
# catch the next one.
#
# ⚠️ A PRIOR MEASUREMENT SAID THIS SECTION COULD NOT BE WRITTEN, and it was
# wrong in a way worth recording. The fourteenth pass measured that the sweep
# reads `running_bins` from /proc unconditionally and concluded that any case
# pinning "a running artifact fails, the same one idle does not" would have to
# work around it, which is why it stopped at the abort path. /proc genuinely
# cannot be redirected — but it does not need to be. A fixture binary can simply
# be RUN, and then /proc reports the truth about it. That is better than a mock:
# it exercises the real readlink-over-/proc path rather than a substitute for
# it. The one requirement is that the fixture bin directory match the sweep
# candidate filter (`*/bin/*`), which "$DBR/bin" does.
#
# ⚠️ ABSOLUTE COUNTS ARE NOT ASSERTED, for the reason the coverage fixture above
# states at length: the candidate list is BIN_DIRS plus the exe of every running
# process, so the totals move between two runs seconds apart. Every check below
# pins the STATUS OF A NAMED FIXTURE ARTIFACT, which is deterministic, and the
# ghost checks pin membership restricted to fixture paths. If you find yourself
# wanting to assert a number here, read that comment first.
if [ -n "$DEPLOY_GO" ]; then
  DBR="$ROOT/deploybranch"
  mkdir -p "$DBR/bin" "$DBR/altbin" "$DBR/repos" "$DBR/staging"
  DBR_PIDS=()
  # Sleeping fixture processes must not outlive the run, including when it is
  # interrupted. The EXIT trap already removes ROOT; this extends it rather than
  # replacing it, because losing the temp-dir cleanup to gain this one would be
  # a poor trade.
  trap 'kill ${DBR_PIDS[*]:-} 2>/dev/null; rm -rf "$ROOT"' EXIT

  # dbr_repo <dir> <module> <body>  — a committed Go main package.
  dbr_repo() {
    local dir="$1" mod="$2" body="$3"
    mkdir -p "$dir"
    git -C "$dir" init -q .
    git -C "$dir" config user.email selftest@localhost
    git -C "$dir" config user.name selftest
    printf 'module %s\n\ngo 1.22\n' "$mod" > "$dir/go.mod"
    printf '%s' "$body" > "$dir/main.go"
    git -C "$dir" add -A
    git -C "$dir" commit -qm init
  }
  DBR_NOOP='package main

func main() {}
'
  # Sleeps far longer than a sweep takes, so the process is unambiguously alive
  # for the whole run and the kill is what ends it, not a race with its exit.
  DBR_SLEEP='package main

import "time"

func main() { time.Sleep(600 * time.Second) }
'
  dbr_build() {  # dbr_build <repo dir> <output> [extra go flags...]
    local dir="$1" out="$2"; shift 2
    ( PATH="$DEPLOY_GO:$PATH"; cd "$dir" && go build "$@" -o "$out" . ) >/dev/null 2>&1
  }

  # --- ok: built from HEAD, nothing since.
  dbr_repo "$DBR/repos/dbrok" dbrok "$DBR_NOOP"
  dbr_build "$DBR/repos/dbrok" "$DBR/bin/dbrok"

  # --- behind / stale: the SAME shape, differing only in how far back the
  # build commit is. Both thresholds are passed explicitly below so the pair
  # pins the boundary itself (`behind >= MAX_BEHIND` promotes to stale) rather
  # than whatever the default happens to be this month.
  dbr_repo "$DBR/repos/dbrbehind" dbrbehind "$DBR_NOOP"
  dbr_build "$DBR/repos/dbrbehind" "$DBR/bin/dbrbehind"
  for dbr_n in 1 2; do
    printf '\n// %s\n' "$dbr_n" >> "$DBR/repos/dbrbehind/main.go"
    git -C "$DBR/repos/dbrbehind" commit -qam "c$dbr_n"
  done
  dbr_repo "$DBR/repos/dbrstale" dbrstale "$DBR_NOOP"
  dbr_build "$DBR/repos/dbrstale" "$DBR/bin/dbrstale"
  for dbr_n in 1 2 3; do
    printf '\n// %s\n' "$dbr_n" >> "$DBR/repos/dbrstale/main.go"
    git -C "$DBR/repos/dbrstale" commit -qam "c$dbr_n"
  done

  # --- no-vcs: -buildvcs=false, so Go stamps a module but no revision.
  dbr_repo "$DBR/repos/dbrnovcs" dbrnovcs "$DBR_NOOP"
  dbr_build "$DBR/repos/dbrnovcs" "$DBR/bin/dbrnovcs" -buildvcs=false

  # --- unmapped: a real module whose last segment names no directory under the
  # repos root. Built from staging/, which REPOS_DIR does not point at.
  dbr_repo "$DBR/staging/dbrnorepo" dbrnorepo "$DBR_NOOP"
  dbr_build "$DBR/staging/dbrnorepo" "$DBR/bin/dbrnorepo"

  # --- orphan-rev: the binary names a commit this repo does not contain. Built
  # in staging and then matched against a SEPARATE repo of the same module name,
  # rather than by rewriting history — a reset leaves the old commit dangling in
  # the object database, where `cat-file -e` still finds it, and the case would
  # silently become an `ok`.
  #
  # ⚠️ THE TWO REPOS MUST DIFFER IN CONTENT. A git commit hash is a pure
  # function of tree, author, message and timestamp, and `dbr_repo` fixes all
  # four — so two repos built from the same body in the same second get the
  # SAME commit hash, the revision is found, and this case quietly passes
  # through the `ok` branch instead. That is not hypothetical: the first draft
  # of this fixture did exactly that and reported `ok`. The differing comment
  # below is load-bearing; do not tidy it away.
  dbr_repo "$DBR/staging/dbrorphan" dbrorphan "// built elsewhere, never committed here
$DBR_NOOP"
  dbr_build "$DBR/staging/dbrorphan" "$DBR/bin/dbrorphan"
  dbr_repo "$DBR/repos/dbrorphan" dbrorphan "$DBR_NOOP"

  # --- no-module: built from an explicit file list, so Go records no module at
  # all and writes the literal `command-line-arguments` as the main package.
  mkdir -p "$DBR/filelist"
  printf '%s' "$DBR_NOOP" > "$DBR/filelist/main.go"
  ( PATH="$DEPLOY_GO:$PATH"; cd "$DBR/filelist" \
      && GO111MODULE=off go build -o "$DBR/bin/dbrnomod" main.go ) >/dev/null 2>&1

  # --- the running pair, and the ghost fixtures.
  #
  # dbrrun is no-vcs AND running; dbrnovcs above is no-vcs and idle. Same
  # status, opposite gating — which is the whole point of the pair, and neither
  # half proves anything alone.
  dbr_repo "$DBR/repos/dbrrun" dbrrun "$DBR_SLEEP"
  dbr_build "$DBR/repos/dbrrun" "$DBR/bin/dbrrun" -buildvcs=false
  # A second copy of the same main package at a different path: the idle decoy
  # the ghost check exists to name.
  dbr_build "$DBR/repos/dbrrun" "$DBR/altbin/dbrrun-ghost" -buildvcs=false

  # One repo shipping two DIFFERENT commands, one running and one idle. This is
  # the negative the ghost rule was written for — "a repo that ships ten
  # commands is not ten ghosts of itself" — and it had lived its whole life as a
  # comment with nothing testing it.
  mkdir -p "$DBR/repos/dbrmulti/cmd/alpha" "$DBR/repos/dbrmulti/cmd/beta"
  git -C "$DBR/repos/dbrmulti" init -q .
  git -C "$DBR/repos/dbrmulti" config user.email selftest@localhost
  git -C "$DBR/repos/dbrmulti" config user.name selftest
  printf 'module dbrmulti\n\ngo 1.22\n' > "$DBR/repos/dbrmulti/go.mod"
  printf '%s' "$DBR_SLEEP" > "$DBR/repos/dbrmulti/cmd/alpha/main.go"
  printf '%s' "$DBR_NOOP"  > "$DBR/repos/dbrmulti/cmd/beta/main.go"
  git -C "$DBR/repos/dbrmulti" add -A
  git -C "$DBR/repos/dbrmulti" commit -qm init
  ( PATH="$DEPLOY_GO:$PATH"; cd "$DBR/repos/dbrmulti" \
      && go build -buildvcs=false -o "$DBR/bin/dbralpha" ./cmd/alpha \
      && go build -buildvcs=false -o "$DBR/bin/dbrbeta"  ./cmd/beta ) >/dev/null 2>&1

  # Two UNRELATED file-list binaries, one running, plus a same-named copy of the
  # running one. This is the regression fixture for the defect found while
  # writing this section: `command-line-arguments` is not a main package, it is
  # the placeholder Go writes when there is none, so keying ghost detection on
  # it collapsed every file-list binary on the box into a single command.
  # Measured on the live fleet before the fix — 11 ghosts reported, two of them
  # (`mangastack-bin`, `podcaststack-bin`) named as idle copies of the running
  # `kayushkin-server`, which they have nothing to do with.
  mkdir -p "$DBR/filelist-run" "$DBR/filelist-other"
  printf '%s' "$DBR_SLEEP" > "$DBR/filelist-run/main.go"
  printf '%s' "$DBR_NOOP"  > "$DBR/filelist-other/main.go"
  ( PATH="$DEPLOY_GO:$PATH"; cd "$DBR/filelist-run" \
      && GO111MODULE=off go build -o "$DBR/bin/dbrflrun" main.go \
      && GO111MODULE=off go build -o "$DBR/altbin/dbrflrun" main.go ) >/dev/null 2>&1
  ( PATH="$DEPLOY_GO:$PATH"; cd "$DBR/filelist-other" \
      && GO111MODULE=off go build -o "$DBR/bin/dbrflother" main.go ) >/dev/null 2>&1

  "$DBR/bin/dbrrun"    & DBR_PIDS+=($!)
  "$DBR/bin/dbralpha"  & DBR_PIDS+=($!)
  "$DBR/bin/dbrflrun"  & DBR_PIDS+=($!)

  # The sweep reads /proc once, at startup, and every "running" assertion below
  # is worthless if it looks before these three have exec'd — the running half
  # of each pair silently becomes the idle half and the checks pass for the
  # wrong reason.
  #
  # ⚠️ This started life as `sleep 1` with a comment calling it load-bearing.
  # Sabotage said otherwise: deleting the sleep reddened NOTHING, because bash
  # takes longer to start the sweep than the kernel takes to exec three
  # binaries. The comment was an unverified claim, which is the expensive kind —
  # the next reader disproves it and reads that as permission to delete the
  # guard. So it is replaced by a precondition that is actually checked: wait
  # for /proc to agree, and then ASSERT it did. A timing hope becomes a fact the
  # run can fail on, and the failure names the cause instead of appearing as
  # three unrelated status mysteries.
  dbr_seen=0
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    dbr_seen=0
    for dbr_pid in "${DBR_PIDS[@]}"; do
      case "$(readlink -f "/proc/$dbr_pid/exe" 2>/dev/null)" in
        "$DBR"/*) dbr_seen=$((dbr_seen + 1)) ;;
      esac
    done
    [ "$dbr_seen" -eq 3 ] && break
    sleep 0.2
  done
  check "deploy branches: the three fixture processes are visible in /proc before the sweep" \
        "3" "$dbr_seen"

  REPOS_DIR="$DBR/repos" BIN_DIRS="$DBR/bin $DBR/altbin" REPORT="$ROOT/dbr.json" \
    MAX_BEHIND=3 MAX_BEHIND_DAYS=3650 \
    bash "$DEPLOY_AUDIT" >/dev/null 2>&1

  # dbr_status <artifact basename> — the status the sweep gave one fixture
  # artifact, or `absent` if it never appeared. Never `report_field`: that
  # helper sends errors to /dev/null, so a missing key or a bad expression
  # prints an empty string that reads exactly like a legitimate empty answer.
  # Both traps are already recorded elsewhere in this file; this avoids them by
  # answering a definite word in every case.
  dbr_status() {
    python3 - "$ROOT/dbr.json" "$1" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
hits = [a["status"] for a in d["artifacts"]
        if a["artifact"].rsplit("/", 1)[-1] == sys.argv[2] and "/deploybranch/" in a["artifact"]]
print(hits[0] if len(hits) == 1 else ("absent" if not hits else "ambiguous:%d" % len(hits)))
PY
  }
  # Membership in a report list, restricted to fixture paths and answering yes/no.
  dbr_in() {  # dbr_in <report key> <artifact basename>
    python3 - "$ROOT/dbr.json" "$1" "$2" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
entries = d[sys.argv[2]]
names = [(e["artifact"] if isinstance(e, dict) else e) for e in entries]
print("yes" if any(n.rsplit("/", 1)[-1] == sys.argv[3] and "/deploybranch/" in n
                   for n in names) else "no")
PY
  }

  check "deploy branches: a binary built from HEAD is ok" \
        "ok" "$(dbr_status dbrok)"
  check "deploy branches: 2 commits past the build, under the threshold, is behind" \
        "behind" "$(dbr_status dbrbehind)"
  check "deploy branches: 3 commits past the build, at the threshold, is stale" \
        "stale" "$(dbr_status dbrstale)"
  check "deploy branches: a binary with no vcs.revision is no-vcs" \
        "no-vcs" "$(dbr_status dbrnovcs)"
  check "deploy branches: a module naming no repo under the root is unmapped" \
        "unmapped" "$(dbr_status dbrnorepo)"
  check "deploy branches: a revision absent from the repo is orphan-rev" \
        "orphan-rev" "$(dbr_status dbrorphan)"
  check "deploy branches: a file-list build carrying no module is no-module" \
        "no-module" "$(dbr_status dbrnomod)"

  # The gating pair. Same status, one running and one not — the distinction the
  # whole gate turns on, and the half a status-only assertion cannot see.
  check "deploy branches: a RUNNING no-vcs artifact is a drift failure" \
        "yes" "$(dbr_in stale_running dbrrun)"
  check "deploy branches: the same status IDLE is not a drift failure" \
        "no" "$(dbr_in stale_running dbrnovcs)"

  # Ghosts.
  check "deploy branches: an idle copy of a running command is named a ghost" \
        "yes" "$(dbr_in ghost_artifacts dbrrun-ghost)"
  check "deploy branches: a repo shipping two commands is not a ghost of itself" \
        "no" "$(dbr_in ghost_artifacts dbrbeta)"
  check "deploy branches: an unrelated file-list binary is not a ghost of a running one" \
        "no" "$(dbr_in ghost_artifacts dbrflother)"
  # The converse, so the check above cannot pass by dropping file-list binaries
  # from ghost detection altogether. That was the tempting fix and it would have
  # thrown away a true finding on this box: /usr/local/bin/kayushkin-server
  # really IS an idle copy of the running one.
  check "deploy branches: a same-named idle file-list copy IS still a ghost" \
        "yes" "$(dbr_in ghost_artifacts dbrflrun)"
  check "deploy branches: artifacts given a filename identity are named in the report" \
        "yes" "$(dbr_in ghost_identity_from_filename dbrnomod)"
  check "deploy branches: an artifact with a real main package is not named there" \
        "no" "$(dbr_in ghost_identity_from_filename dbrok)"

  # --- the reader half: does the ok line claim a comparison that never happened?
  #
  # Four of the seven statuses above never reach `git rev-list --count rev..HEAD`
  # — unmapped, no-vcs, orphan-rev and no-module each continue before it, because
  # the sweep could not find the repo, the revision or the module to compare
  # against. All four still land in `artifacts`, and so in artifacts_total, and
  # the reader printed "all N deployed artifacts match their committed HEAD" over
  # the lot. Measured on a report derived from the live 2026-08-22 sweep: 28
  # artifacts, 6 of them never compared, and that sentence printed anyway.
  #
  # This is the same defect the coverage section above fixed one layer out. There
  # the uncounted artifacts were OUTSIDE artifacts_total (the not-a-Go-binary
  # hatch); here they are INSIDE it. That repair made the DENOMINATOR honest and
  # left the NUMERATOR still overclaiming.
  #
  # stale_running and stale_wip are cleared for the same reason dcov-good.json
  # clears them: the fixture bin dirs are swept alongside every running process
  # on this box, so the reader would exit 1 on its own merits and every ok-path
  # check below would pass with the repair deleted.
  python3 - "$ROOT/dbr.json" "$ROOT/dbr-good.json" <<'DBRGOOD'
import json, sys
d = json.load(open(sys.argv[1]))
d["stale_running"] = []
d["stale_wip"] = []
json.dump(d, open(sys.argv[2], "w"))
DBRGOOD
  dbr_good_out=$(REPORT="$ROOT/dbr-good.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
  dbr_good_rc=$?

  # ⚠️ NO ABSOLUTE COUNT IS ASSERTED, for the reason stated at the head of this
  # section: the sweep also considers the exe of every running process, so a
  # binary outside the fixture can add an uncompared row between two runs
  # seconds apart. What is deterministic is that all four uncompared statuses are
  # present in this report and that each is NAMED.
  check "deploy ok line: it stops saying ALL artifacts match when some were never compared" \
        "yes" \
        "$(case "$dbr_good_out" in "ok: all "*) echo "no: $dbr_good_out" ;; ok:*) echo yes ;; *) echo "no: $dbr_good_out" ;; esac)"
  check "deploy ok line: it says outright that some artifacts were never compared" \
        "yes" \
        "$(case "$dbr_good_out" in *"were never compared to one"*) echo yes ;; *) echo "no: $dbr_good_out" ;; esac)"
  # Each status by name, so a breakdown that collapses the four into one number —
  # or silently drops one of them — cannot pass. no-vcs is the status shared with
  # a RUNNING fixture artifact, which is why it has to appear here as well as in
  # stale_running above.
  for dbr_uncompared in unmapped no-vcs orphan-rev no-module; do
    check "deploy ok line: the breakdown names $dbr_uncompared" \
          "yes" \
          "$(case "$dbr_good_out" in *" $dbr_uncompared"*) echo yes ;; *) echo "no: $dbr_good_out" ;; esac)"
  done

  # --- the two over-correction arms. The repair states what was checked; it must
  # not start GATING on it. Whether an unmapped artifact should go red, and
  # whether a reader should refuse a report holding too many of them, are options
  # A and B of card df353a8e and are not answered here. Without these two arms a
  # repair that failed the check outright would satisfy every assertion above and
  # read as diligence.
  check "deploy ok line: an uncompared artifact is still not a failure" \
        "0" "$dbr_good_rc"
  check "deploy ok line: a report holding uncompared artifacts is not refused" \
        "yes" \
        "$(case "$dbr_good_out" in FAIL:*) echo "no: $dbr_good_out" ;; *) echo yes ;; esac)"

  # The converse, and it is load-bearing: without it every check above is
  # satisfied by a reader that prints the uncompared clause unconditionally,
  # which would be a second false claim in the other direction.
  python3 - "$ROOT/dbr-good.json" "$ROOT/dbr-allcompared.json" <<'DBRALL'
import json, sys
d = json.load(open(sys.argv[1]))
d["artifacts"] = [a for a in d["artifacts"] if a["status"] in ("ok", "behind", "stale")]
d["artifacts_total"] = len(d["artifacts"])
d["executables_scanned"] = d["artifacts_total"] + len(d["skipped_not_go"])
json.dump(d, open(sys.argv[2], "w"))
DBRALL
  dbr_all_out=$(REPORT="$ROOT/dbr-allcompared.json" bash "$HERE/repo-deploy-status.sh" 2>&1)
  check "deploy ok line: a report where everything WAS compared still says all of them match" \
        "yes" \
        "$(case "$dbr_all_out" in "ok: all "*"deployed artifacts match their repo"*"default branch within"*) echo yes ;; *) echo "no: $dbr_all_out" ;; esac)"

  kill "${DBR_PIDS[@]}" 2>/dev/null
  wait "${DBR_PIDS[@]}" 2>/dev/null
  DBR_PIDS=()
else
  echo "SKIP  deploy status branch fixture (no go toolchain)"
fi

# -------------------------------------------------------------- fixture NUL
# --nul asks whether a committed SOURCE file has gone binary. One raw NUL byte
# is enough: the `grep` every agent on this box runs is a ugrep wrapper invoked
# with -I, so the file then answers every content search with zero matches, no
# error and no warning, and a census phrased as "grep found N" silently excludes
# it. Two files on this box carried one for three weeks each.
#
# ⚠️ Every NUL below is written by python from an ESCAPE, never typed as a
# literal byte into this file. That is not fastidiousness: the first draft of
# the in-repo scan that found the original defect walked `src/` alone, and
# writing the next line of that draft copied a raw NUL into the scanning file
# itself, which then sat green while being binary and unsearchable. A selftest
# for this guard is the single file most likely to acquire the defect it tests
# for, and it would do so invisibly — `cat`, an editor and a diff all draw a NUL
# as nothing at all.
NUL="$ROOT/nul-fixture"
mkdir -p "$NUL"

# make_nul_repo <dir> <relative path> <clean|withnul>
# The file is written by python so the byte comes from an escape. A repo with
# no path argument gets a committed HEAD and no source file at all.
make_nul_repo() {
  local dir="$1" relpath="${2:-}" kind="${3:-clean}"
  mkdir -p "$dir"
  git -C "$dir" init -q .
  git -C "$dir" config user.email selftest@localhost
  git -C "$dir" config user.name selftest
  if [ -n "$relpath" ]; then
    mkdir -p "$dir/$(dirname "$relpath")"
    DEST="$dir/$relpath" KIND="$kind" python3 -c '
import os
payload = b"package main\n\nfunc main() {}\n"
if os.environ["KIND"] == "withnul":
    # The real shape: a composite key built with a literal separator instead of
    # the escape. One byte, mid-file, invisible in every normal rendering.
    payload = b"package main\n\nconst sep = \"a\x00b\"\n"
with open(os.environ["DEST"], "wb") as fh:
    fh.write(payload)
'
  fi
  # Something to commit even when there is no source file, so HEAD resolves.
  printf 'fixture\n' > "$dir/.keep"
  git -C "$dir" add -A
  git -C "$dir" commit -qm init
}

make_nul_repo "$NUL/nulclean"     "main.go"                 clean
make_nul_repo "$NUL/nuldirty"     "internal/key.go"         withnul
make_nul_repo "$NUL/nulgenerated" "dist/assets/bundle.js"   withnul

# A NUL in a .png is not a defect, and a committed compiled binary is --elf's
# job. Written the same way so the fixture cannot drift from the others.
mkdir -p "$NUL/nulimage"
git -C "$NUL/nulimage" init -q .
git -C "$NUL/nulimage" config user.email selftest@localhost
git -C "$NUL/nulimage" config user.name selftest
DEST="$NUL/nulimage/logo.png" python3 -c '
import os
with open(os.environ["DEST"], "wb") as fh:
    fh.write(b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00")
'
git -C "$NUL/nulimage" add -A
git -C "$NUL/nulimage" commit -qm init

REPOS_DIR="$NUL" REPORT="$ROOT/nul.json" bash "$AUDIT" --nul >/dev/null 2>&1

# The positive control, and it comes first. Every other assertion in this
# section is about the guard declining to fire; none of them is worth anything
# until the guard is shown able to fire at all. A scan that reads no bytes would
# satisfy all of them.
check "nul: a raw NUL in a committed source file is a failure" \
      "1 nuldirty" \
      "$(report_field "$ROOT/nul.json" 'str(d["failed"]) + " " + ",".join(f["repo"] for f in d["failures"])')"
check "nul: the failure names the file and the byte count, not just the repo" \
      "yes" \
      "$(report_field "$ROOT/nul.json" '"yes" if "internal/key.go (1 NUL)" in d["failures"][0]["detail"] else repr(d["failures"][0]["detail"])')"
check "nul: a source file with no NUL passes" \
      "ok" \
      "$(report_field "$ROOT/nul.json" '[r["status"] for r in d["results"] if r["repo"] == "nulclean"][0]')"

# Scoping, both directions. Each of these would be a false positive that makes
# the guard noise, and noise is how a guard earns being ignored.
check "nul: a NUL in a .png is not a source defect — that is --elf's axis" \
      "ok" \
      "$(report_field "$ROOT/nul.json" '[r["status"] for r in d["results"] if r["repo"] == "nulimage"][0]')"
check "nul: a NUL in a generated tree does not fail the repo" \
      "ok" \
      "$(report_field "$ROOT/nul.json" '[r["status"] for r in d["results"] if r["repo"] == "nulgenerated"][0]')"
# ...but it is NAMED. Excluding it silently would be the same defect the whole
# family refuses: the reader could not tell "no generated blob carries one" from
# "the mode does not look at generated blobs".
check "nul: a generated blob carrying a NUL is named in the report, not dropped" \
      "nulgenerated/dist/assets/bundle.js 1" \
      "$(report_field "$ROOT/nul.json" '" ".join([d["generated_with_nul"][0]["path"], str(d["generated_with_nul"][0]["nul_count"])]) if d.get("generated_with_nul") else "MISSING"')"

check "nul: the accounting closes" "0" "$(identity "$ROOT/nul.json")"

# The floor, and the fixture that makes it testable. `nulempty` has a committed
# HEAD and not one file with a source extension, so the sweep judges it — ok+
# failed is non-zero and every other refusal in the reader passes in turn —
# while reading zero bytes of source.
#
# This is the failure mode unique to this guard: a walk that opens no file finds
# no NUL byte, so "scanned nothing" and "found nothing" produce an identical,
# self-consistent, green report. It is the same equivalence a raw NUL creates in
# a content search, which is why the guard has to refuse it about itself.
FLOOR="$ROOT/nul-floor"
mkdir -p "$FLOOR"
make_nul_repo "$FLOOR/nulempty"
REPOS_DIR="$FLOOR" REPORT="$ROOT/nul-floor.json" bash "$AUDIT" --nul >/dev/null 2>&1
check "nul: a repo with no source file still gets judged, so no other refusal catches this" \
      "1 0" \
      "$(report_field "$ROOT/nul-floor.json" 'str(d["ok"] + d["failed"]) + " " + str(d["files_scanned"])')"
floor_out=$(REPORT="$ROOT/nul-floor.json" MIN_FILES_SCANNED=5 bash "$HERE/repo-nul-status.sh" 2>&1)
floor_rc=$?
check "nul: the reader refuses a sweep that read no source instead of calling it a clean fleet" \
      "1 yes" \
      "$floor_rc $(case "$floor_out" in *"read only 0 source files"*) echo yes ;; *) echo "no: $floor_out" ;; esac)"
# The other side of the floor: it must not refuse a sweep that DID read source.
# Without this, a floor of infinity would pass the case above and break the guard
# entirely — the refusal has to be shown selective, not merely present.
green_out=$(REPORT="$ROOT/nul.json" MIN_FILES_SCANNED=2 bash "$HERE/repo-nul-status.sh" 2>&1)
check "nul: the floor does not refuse a sweep that did read source" \
      "no" \
      "$(case "$green_out" in *"read only"*) echo "yes: $green_out" ;; *) echo no ;; esac)"

# A --nul report fed to a sibling reader must be refused on mode, and vice
# versa. The sweep takes its mode from a flag and its path from REPORT=, so the
# pairing can be wrong, and a mismatched report names repos for a defect they do
# not have.
mismatch_out=$(REPORT="$ROOT/nul.json" bash "$HERE/repo-elf-status.sh" 2>&1)
check "nul: the elf reader refuses a --nul report rather than reading its counts" \
      "yes" \
      "$(case "$mismatch_out" in *"not an --elf report"*) echo yes ;; *) echo "no: $mismatch_out" ;; esac)"
mismatch_out=$(REPORT="$ROOT/cov-elf.json" bash "$HERE/repo-nul-status.sh" 2>&1)
check "nul: the nul reader refuses an --elf report rather than reading its counts" \
      "yes" \
      "$(case "$mismatch_out" in *"not a --nul report"*) echo yes ;; *) echo "no: $mismatch_out" ;; esac)"

# ------------------------------------------------------ fixture EMPTY SWEEP
# The sweep does not treat "discovered nothing" as a refusal. An empty repos root
# exits 0 and writes repos_total=0 with no `aborted` and no `only`, so every check
# the readers already carried passed in turn and they printed "ok: 0/0 repos build
# from a clean clone of HEAD" — green, fresh, self-consistent, covering nothing.
# It is the --only defect without the flag, and it needs no bug to reach: the root
# comes from REPOS_DIR, and this guard runs from a systemd unit whose Environment
# has already been wrong twice in this file's history.
EMPTY="$ROOT/empty-root"
mkdir -p "$EMPTY"
for mode_reader in ":build:repo-build-audit-status.sh" \
                   "--smoke:smoke:repo-smoke-status.sh" \
                   "--elf:elf:repo-elf-status.sh" \
                   "--nul:nul:repo-nul-status.sh"; do
  flag="${mode_reader%%:*}"; rest="${mode_reader#*:}"
  tag="${rest%%:*}"; reader="${rest#*:}"
  # shellcheck disable=SC2086
  REPOS_DIR="$EMPTY" REPORT="$ROOT/empty-$tag.json" bash "$AUDIT" $flag >/dev/null 2>&1
  check "empty: a $tag sweep of an empty root judges nothing" \
        "0" "$(report_field "$ROOT/empty-$tag.json" 'd["ok"] + d["failed"]')"
  # `ok + failed` is deliberately NOT enough, and this pair is here because the
  # check above was green throughout the whole life of a real bug. Discovery
  # globbed "$REPOS_DIR"/*/ without nullglob, so an empty root yielded the
  # PATTERN as a directory name and --elf booked a repository literally called
  # `*` — as `unguarded`, which is counted by neither `ok` nor `failed`. The
  # denominator every reader prints said 1 while the assertion above said 0 and
  # both were reporting the same run. Pin the count the readers actually use,
  # and pin the name too: a future miscount that happens to land on zero would
  # slip past a bare total, and the name is what made the defect legible.
  check "empty: a $tag sweep counts no repository at all, not merely no verdict" \
        "0" "$(report_field "$ROOT/empty-$tag.json" 'd["repos_total"]')"
  check "empty: a $tag sweep invents no repository from the unexpanded glob" \
        "[]" "$(report_field "$ROOT/empty-$tag.json" '[r["repo"] for r in d.get("results") or []]')"
  # Pinned because it is the whole reason a count check is needed: if the sweep
  # DID record an abort here, the pre-existing abort check would already catch
  # this and the refusal below would be untestable dead code.
  check "empty: a $tag sweep records no abort, so only a count check can catch it" \
        "None" "$(report_field "$ROOT/empty-$tag.json" 'repr(d.get("aborted"))')"
  empty_out=$(REPORT="$ROOT/empty-$tag.json" bash "$HERE/$reader" 2>&1)
  empty_rc=$?
  check "empty: $reader refuses a sweep that judged nothing instead of calling it a clean fleet" \
        "1 yes" \
        "$empty_rc $(case "$empty_out" in *"judged 0 repositories"*) echo yes ;; *) echo "no: $empty_out" ;; esac)"
done

# --node needs npm, so it cannot ride the loop above. It gets its own gated case
# rather than none: the first draft left it out, and deleting the node refusal
# then changed nothing in this file — an assertion that only looks like one.
if command -v npm >/dev/null 2>&1; then
  REPOS_DIR="$EMPTY" REPORT="$ROOT/empty-node.json" bash "$AUDIT" --node >/dev/null 2>&1
  check "empty: a node sweep of an empty root judges nothing" \
        "0" "$(report_field "$ROOT/empty-node.json" 'd["ok"] + d["failed"]')"
  # Same pair as the loop above, but it is NOT the same assertion, and the
  # difference is written down because the first draft of this comment got it
  # wrong. The other three modes count directories, so an unexpanded glob
  # becomes a counted repository; node counts PACKAGES, emitted row by row from
  # `git ls-tree` against each candidate. A path that does not exist yields no
  # rows, so node contributes nothing whatever the glob does.
  #
  # Verified, not assumed: with nullglob removed AND node's `git -C rev-parse`
  # guard deleted, these two stayed green while the elf pair went red. So node
  # is immune structurally, not by the lucky ordering that saved build and
  # smoke. This pair is a regression pin on the count — it cannot detect the
  # `*` defect, and must not be cited as coverage for it.
  check "empty: a node sweep counts no package at all, not merely no verdict" \
        "0" "$(report_field "$ROOT/empty-node.json" 'd["repos_total"]')"
  check "empty: a node sweep invents no package from the unexpanded glob" \
        "[]" "$(report_field "$ROOT/empty-node.json" '[r["repo"] for r in d.get("results") or []]')"
  check "empty: a node sweep records no abort, so only a count check can catch it" \
        "None" "$(report_field "$ROOT/empty-node.json" 'repr(d.get("aborted"))')"
  empty_out=$(REPORT="$ROOT/empty-node.json" bash "$HERE/repo-node-status.sh" 2>&1)
  empty_rc=$?
  check "empty: repo-node-status.sh refuses a sweep that judged nothing instead of calling it a clean fleet" \
        "1 yes" \
        "$empty_rc $(case "$empty_out" in *"judged 0 packages"*) echo yes ;; *) echo "no: $empty_out" ;; esac)"
else
  echo "SKIP  node empty-sweep fixture (npm is not on PATH)"
fi

# ---------------------------------------------------------- fixture SETTINGS
# --settings runs each converted repo's own environment-read scan from a clean
# clone. The fixture stands a stub llm-bridge beside the repos, so a repo can
# import servicesettings and resolve it through a relative `replace` exactly as
# the real stores do, with no network and no real repo cloned.
#
# Each repo below is one route a converted service can take out of the scan,
# plus the ones that must not count as converted at all. `pass` is the control:
# without it every red case here would pass against a mode that fails everything.
if command -v go >/dev/null 2>&1; then
  SET="$ROOT/settings-root"
  mkdir -p "$SET/llm-bridge/servicesettings"
  printf 'module github.com/kayushkin/llm-bridge\n\ngo 1.22\n' > "$SET/llm-bridge/go.mod"
  printf 'package servicesettings\n\nconst Name = "stub"\n' > "$SET/llm-bridge/servicesettings/servicesettings.go"
  git -C "$SET/llm-bridge" init -q .
  git -C "$SET/llm-bridge" -c user.email=s@l -c user.name=s add -A
  git -C "$SET/llm-bridge" -c user.email=s@l -c user.name=s commit -qm init

  # settings_repo <name> <scan test file body or -> <import from test only: yes|no>
  settings_repo() {
    local dir="$SET/$1"
    mkdir -p "$dir"
    printf 'module example.com/%s\n\ngo 1.22\n\nrequire github.com/kayushkin/llm-bridge v0.0.0\n\nreplace github.com/kayushkin/llm-bridge => ../llm-bridge\n' "$1" > "$dir/go.mod"
    if [ "$3" = "yes" ]; then
      printf 'package main\n\nfunc main() {}\n' > "$dir/main.go"
      printf 'package main\n\nimport (\n\t"testing"\n\n\t"github.com/kayushkin/llm-bridge/servicesettings"\n)\n\nfunc TestStub(t *testing.T) { _ = servicesettings.Name }\n' > "$dir/stub_test.go"
    else
      printf 'package main\n\nimport "github.com/kayushkin/llm-bridge/servicesettings"\n\nfunc main() { _ = servicesettings.Name }\n' > "$dir/main.go"
    fi
    [ "$2" = "-" ] || printf '%s\n' "$2" > "$dir/settings_test.go"
    git -C "$dir" init -q .
    git -C "$dir" -c user.email=s@l -c user.name=s add -A
    git -C "$dir" -c user.email=s@l -c user.name=s commit -qm init
  }
  scan='package main

import "testing"

func TestEveryEnvironmentVariableTheServiceReadsIsDeclared(t *testing.T) {}'
  settings_repo pass "$scan" no
  settings_repo noscan - no
  settings_repo red "${scan/\{\}/{ t.Fatal(\"main.go reads UNDECLARED\") \}}" no
  settings_repo tagged "//go:build never

$scan" no
  settings_repo skipped "${scan/\{\}/{ t.Skip(\"control\") \}}" no
  settings_repo testonly - yes
  mkdir -p "$SET/notgo"   # no go.mod: named in without_go_mod

  REPOS_DIR="$SET" REPORT="$ROOT/settings.json" bash "$AUDIT" --settings >"$ROOT/settings.out" 2>&1
  status_of() { report_field "$ROOT/settings.json" "[r[\"stage\"] + \":\" + r[\"status\"] for r in d[\"results\"] if r[\"repo\"] == \"$1\"][0]"; }
  check "settings: a converted repo whose scan passes is ok" "-:ok" "$(status_of pass)"
  check "settings: importing the library with no scan test fails" "no-scan-test:fail" "$(status_of noscan)"
  check "settings: a failing scan fails the repo" "test:fail" "$(status_of red)"
  check "settings: a scan behind a build tag did not run, and fails" "count:fail" "$(status_of tagged)"
  check "settings: a skipped scan did not run, and fails" "count:fail" "$(status_of skipped)"
  check "settings: a repo importing the library only from a test is not converted" \
        "[{'repo': 'llm-bridge', 'ships_main_package': False}, {'repo': 'testonly', 'ships_main_package': True}]" \
        "$(report_field "$ROOT/settings.json" 'd["without_servicesettings"]')"
  check "settings: only the scans that passed are counted toward the floor" \
        "1" "$(report_field "$ROOT/settings.json" 'd["scan_tests_passed"]')"
  check "settings: the coverage accounting closes" "0" "$(identity "$ROOT/settings.json")"

  settings_out=$(REPORT="$ROOT/settings.json" bash "$HERE/repo-settings-status.sh" 2>&1)
  check "settings: repo-settings-status.sh fails the fleet and names a culprit" \
        "1 yes" "$? $(case "$settings_out" in *"noscan (no-scan-test)"*) echo yes ;; *) echo "no: $settings_out" ;; esac)"

  REPOS_DIR="$SET" REPORT="$ROOT/settings-only.json" bash "$AUDIT" --settings --only pass >/dev/null 2>&1
  settings_out=$(REPORT="$ROOT/settings-only.json" MIN_SCAN_TESTS_PASSED=1 bash "$HERE/repo-settings-status.sh" 2>&1)
  check "settings: repo-settings-status.sh refuses a --only sweep" \
        "1 yes" "$? $(case "$settings_out" in *"ran with --only pass"*) echo yes ;; *) echo "no: $settings_out" ;; esac)"
  python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); d["only"]=""; json.dump(d, open(sys.argv[2], "w"))' \
    "$ROOT/settings-only.json" "$ROOT/settings-green.json"
  settings_out=$(REPORT="$ROOT/settings-green.json" MIN_SCAN_TESTS_PASSED=1 bash "$HERE/repo-settings-status.sh" 2>&1)
  check "settings: repo-settings-status.sh passes a clean sweep over the floor" \
        "0 yes" "$? $(case "$settings_out" in ok:*) echo yes ;; *) echo "no: $settings_out" ;; esac)"
  settings_out=$(REPORT="$ROOT/settings-green.json" MIN_SCAN_TESTS_PASSED=2 bash "$HERE/repo-settings-status.sh" 2>&1)
  check "settings: repo-settings-status.sh refuses the same sweep under the floor" \
        "1 yes" "$? $(case "$settings_out" in *"passed only 1 scan tests"*) echo yes ;; *) echo "no: $settings_out" ;; esac)"
else
  echo "SKIP  settings fixture (go is not on PATH)"
fi

# ------------------------------------------------------- fixture TEST SCOPE
# `go test ./...` omits tag-gated test files without saying so, and --with-tests
# used to print a green over that silence. Card `2e96a48b`; measured 2026-08-22
# over 73 Go repositories, two of which hold 16 such entry points, and when the
# 355th pass first executed the four gated files THREE WERE RED.
#
# Two repositories, because one is not enough to tell the two failure directions
# apart: `gated` has a test file behind an opt-in tag and `clean` has none, so a
# wiring that reports everything and one that reports nothing each pass half.
SCOPEFIX="$ROOT/with-gated-tests"
mkdir -p "$SCOPEFIX"
make_repo "$SCOPEFIX/gated" -
make_repo "$SCOPEFIX/clean" -
for r in gated clean; do
  printf 'package %s\n\nimport "testing"\n\nfunc TestPlain(t *testing.T) {}\n' "$r" \
    > "$SCOPEFIX/$r/plain_test.go"
done
# Two entry points and a helper, so a wiring that counts every func over-reports.
printf '//go:build slow\n\npackage gated\n\nimport "testing"\n\nfunc TestGatedOne(t *testing.T) {}\nfunc TestGatedTwo(t *testing.T) {}\nfunc gatedHelper() {}\n' \
  > "$SCOPEFIX/gated/gated_test.go"
for r in gated clean; do
  git -C "$SCOPEFIX/$r" add -A
  git -C "$SCOPEFIX/$r" commit -qm tests
done

REPOS_DIR="$SCOPEFIX" REPORT="$ROOT/scope-with-tests.json" \
  bash "$AUDIT" --with-tests >/dev/null 2>&1
check "scope: every repo the test stage ran over gets a row, clean ones included" \
      "2" "$(report_field "$ROOT/scope-with-tests.json" 'd["test_scope_stated"]')"
check "scope: only the repo with a tag-gated test file is named as unbuilt" \
      "['gated']" \
      "$(report_field "$ROOT/scope-with-tests.json" 'd["repos_with_unbuilt_tests"]')"
check "scope: the line counts entry points, not every func in the gated file" \
      "yes" \
      "$(report_field "$ROOT/scope-with-tests.json" \
         '"yes" if any(r["repo"]=="gated" and "2 test funcs" in r["scope"] and "-tags slow" in r["scope"] for r in d["test_scope"]) else [r["scope"] for r in d["test_scope"]]')"
# The other direction. A repo that really did build everything must SAY so:
# silence there would be indistinguishable from a repo nobody asked about.
check "scope: a repo with nothing gated states that it built every test file" \
      "yes" \
      "$(report_field "$ROOT/scope-with-tests.json" \
         '"yes" if any(r["repo"]=="clean" and "built every test file" in r["scope"] for r in d["test_scope"]) else [r["scope"] for r in d["test_scope"]]')"

# Without --with-tests no test ran, so there is no green whose scope needs
# stating and the field must be absent rather than empty. An empty list would
# read as "asked, and nothing was unbuilt".
REPOS_DIR="$SCOPEFIX" REPORT="$ROOT/scope-no-tests.json" \
  bash "$AUDIT" >/dev/null 2>&1
check "scope: a run that executed no test claims no scope at all" \
      "None" "$(report_field "$ROOT/scope-no-tests.json" 'repr(d.get("test_scope"))')"

# The module lives outside this repository. When it is missing the report must
# say UNSTATED per repo — an absent scope and a clean scope must not read alike,
# which is the whole failure this wiring exists to remove, one layer up.
SCOPE_MODULE="$ROOT/no-such-module.py" REPOS_DIR="$SCOPEFIX" \
  REPORT="$ROOT/scope-missing-module.json" bash "$AUDIT" --with-tests >/dev/null 2>&1
check "scope: a missing scope module is named, not silently read as clean" \
      "['clean', 'gated']" \
      "$(report_field "$ROOT/scope-missing-module.json" 'sorted(d["test_scope_unstated"])')"
check "scope: a missing scope module names no repo as clean" \
      "[]" \
      "$(report_field "$ROOT/scope-missing-module.json" 'd["repos_with_unbuilt_tests"]')"


# ------------------------------------------------- fixture DETAIL PAST THE NOISE
# A red repo must name the test that reddened it.
#
# `go test ./...` prints one line per package, so a repo with many packages emits
# a wall of `?  pkg [no test files]` BEFORE the first `--- FAIL:`. The detail
# field used to be the head of that stream, so for a repo of this shape it stored
# six `?` lines and named nothing. Measured over three stored fleet sweeps, 4 of
# 13 stage=test failures had a detail naming no test — `logstack` in every sweep
# since 2026-08-22, and `scheduler`.
#
# The fixture is built to that shape deliberately: the failing package sorts LAST,
# behind enough silent packages to bury the failure past any fixed head cut. A
# fixture with one package would pass either way and pin nothing.
# Scored per defect rather than only against the shipped state, and the matrix is
# the reason this comment exists (128 arms total; only the nine below move):
#
#                                        break      break      break
#   arm                                  selection  writer     both
#   -----------------------------------  ---------  ---------  ---------
#   names the TEST                       RED        pass       RED
#   carries the assertion                RED        pass       RED
#   boilerplate does not crowd it out    RED        pass       PASS  <--
#   a tab is not cut at the tab          RED        RED        RED
#   the tab itself survives              pass       RED        RED
#   KNOWN-NEGATIVE single-package repo   pass       pass       pass
#   build break reports compiler error   pass       pass       pass
#   build break drops the '#' header     pass       pass       pass
#
# ⭐ Read the marked row. "Boilerplate does not crowd it out" catches the
# selection defect on its own and PASSES when both defects are present -- the
# writer defect cuts the boilerplate away before that arm can see it, so one
# defect masks the arm for the other. Anyone scoring this set the obvious way
# (revert the whole change, count the reds) gets 4 and never learns that.
# **Score each defect separately, or an arm set under-reports its own power.**
DET="$ROOT/detail"
mkdir -p "$DET"
make_repo "$DET/noisy" -
for i in 1 2 3 4 5 6 7 8; do
  mkdir -p "$DET/noisy/apkg$i"
  printf 'package apkg%s\n\nfunc Unused%s() int { return %s }\n' "$i" "$i" "$i" \
    > "$DET/noisy/apkg$i/a.go"
done
mkdir -p "$DET/noisy/zlast"
printf 'package zlast\n\nfunc Answer() int { return 41 }\n' > "$DET/noisy/zlast/z.go"
cat > "$DET/noisy/zlast/z_test.go" <<'GOEOF'
package zlast

import "testing"

func TestTheAnswerIsPinned(t *testing.T) {
	if Answer() != 42 {
		t.Fatalf("expected 42, got %d", Answer())
	}
}
GOEOF
git -C "$DET/noisy" add -A
git -C "$DET/noisy" commit -qm packages

if command -v go >/dev/null 2>&1; then
  REPORTD="$ROOT/detail.json"
  REPOS_DIR="$DET" REPORT="$REPORTD" bash "$AUDIT" --with-tests >"$ROOT/detail.out" 2>&1
  det_detail=$(report_field "$REPORTD" '([f["detail"] for f in d.get("failures") or []] or [""])[0]')

  check "detail: the noisy repo is red at the test stage in the first place" \
        "1 test" \
        "$(report_field "$REPORTD" 'd["failed"]') $(report_field "$REPORTD" '([f["stage"] for f in d.get("failures") or []] or ["-"])[0]')"

  # The headline. Without the fix this is "no", and every other arm here still passes.
  check "detail: a red repo names the TEST that reddened it" \
        "yes" \
        "$(case "$det_detail" in *"--- FAIL: TestTheAnswerIsPinned"*) echo yes ;; *) echo "no: ${det_detail:0:70}" ;; esac)"

  # Naming the test is not enough — the assertion is what a reader acts on.
  check "detail: it carries the assertion, not only the test name" \
        "yes" \
        "$(case "$det_detail" in *"expected 42, got 41"*) echo yes ;; *) echo "no: ${det_detail:0:70}" ;; esac)"

  # TWO independent defects produced the empty answer, and each needs its own arm.
  # Measured as a 2x2 over the same fixture:
  #
  #   selection  writer   stored detail
  #   ---------  ------   --------------------------------------------------
  #      no        no     "?   "                        <- what shipped
  #      no       yes     six lines of [no test files]  <- names nothing
  #     yes        no     "--- FAIL: ... got 41 FAIL"   <- cut at the first tab
  #     yes       yes     the whole line                <- correct
  #
  # So this arm — boilerplate must not crowd the failure out — is only
  # NON-VACUOUS once the writer is fixed. With the writer broken the detail is
  # four characters and contains no boilerplate either, and the arm passes for
  # the wrong reason. It is kept because it is the arm that catches a regression
  # in the SELECTION once the writer is right.
  check "detail: the package boilerplate does not crowd the failure out" \
        "yes" \
        "$(case "$det_detail" in *"[no test files]"*) echo "no: ${det_detail:0:70}" ;; *) echo yes ;; esac)"

  # And the writer half. `go test` output is tab-separated, and the results array
  # is too, so a report writer taking only the first field after `seconds` cut
  # every detail at its first embedded tab. Pin that a detail carrying a tab
  # survives it, by asserting on text that sits AFTER one.
  check "detail: a detail carrying a tab is not cut at the tab" \
        "yes" \
        "$(case "$det_detail" in *"noisy/zlast"*) echo yes ;; *) echo "no: ${det_detail:0:90}" ;; esac)"
  check "detail: and the tab itself survives, so the field is not silently reflowed" \
        "yes" \
        "$(case "$det_detail" in *"$(printf '\t')"*) echo yes ;; *) echo "no: ${det_detail:0:90}" ;; esac)"

  # KNOWN-NEGATIVE. A repo whose failure is already the first line must be
  # untouched by the change — otherwise the new filter is rewriting details that
  # were correct, and every arm above would still be green.
  SHALLOW="$ROOT/detail-shallow"
  mkdir -p "$SHALLOW"
  make_repo "$SHALLOW/plain" -
  printf 'package plain\n\nfunc Answer() int { return 41 }\n' > "$SHALLOW/plain/p.go"
  cat > "$SHALLOW/plain/p_test.go" <<'GOEOF'
package plain

import "testing"

func TestPlainIsPinned(t *testing.T) {
	if Answer() != 42 {
		t.Fatalf("expected 42, got %d", Answer())
	}
}
GOEOF
  git -C "$SHALLOW/plain" add -A
  git -C "$SHALLOW/plain" commit -qm plain
  REPORTS="$ROOT/detail-shallow.json"
  REPOS_DIR="$SHALLOW" REPORT="$REPORTS" bash "$AUDIT" --with-tests >"$ROOT/detail-shallow.out" 2>&1
  sh_detail=$(report_field "$REPORTS" '([f["detail"] for f in d.get("failures") or []] or [""])[0]')
  check "detail: KNOWN-NEGATIVE a single-package repo already named its test and still does" \
        "yes" \
        "$(case "$sh_detail" in "--- FAIL: TestPlainIsPinned"*) echo yes ;; *) echo "no: ${sh_detail:0:70}" ;; esac)"

  # A build break must still report the compiler error, not be filtered away by
  # a rule written for test output. The `# package` header stays dropped.
  BROKE="$ROOT/detail-build"
  mkdir -p "$BROKE"
  make_repo "$BROKE/broken" -
  printf 'package broken\n\nfunc Bad() int { return undefinedSymbol }\n' > "$BROKE/broken/b.go"
  git -C "$BROKE/broken" add -A
  git -C "$BROKE/broken" commit -qm broken
  REPORTB="$ROOT/detail-build.json"
  REPOS_DIR="$BROKE" REPORT="$REPORTB" bash "$AUDIT" >"$ROOT/detail-build.out" 2>&1
  b_detail=$(report_field "$REPORTB" '([f["detail"] for f in d.get("failures") or []] or [""])[0]')
  check "detail: a build break still reports its compiler error" \
        "yes" \
        "$(case "$b_detail" in *"undefinedSymbol"*) echo yes ;; *) echo "no: ${b_detail:0:70}" ;; esac)"
  check "detail: a build break still drops go's '# package' header line" \
        "yes" \
        "$(case "$b_detail" in "#"*) echo "no: ${b_detail:0:70}" ;; *) echo yes ;; esac)"
else
  echo "SKIP  detail fixture (go is not on PATH)"
fi

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
