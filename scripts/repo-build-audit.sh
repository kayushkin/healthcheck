#!/usr/bin/env bash
#
# repo-build-audit — build every Go repo in ~/repos from a CLEAN CLONE of its
# committed HEAD, and report the ones that don't compile.
#
# Why this exists
# ---------------
# On 2026-07-12 a sweep found SEVEN repos whose committed tree did not build —
# three of them running production services. downloadstack had been broken for
# 3.5 months, serving from a binary that could no longer be rebuilt from its own
# source. Every one was the same shape: a rename or removal was finished in the
# source and a caller was left behind.
#
# Not one was noticed, because nothing ever built these repos from a clean
# checkout. A working tree builds for reasons that do not survive a fresh clone:
# stale build artifacts, sibling directories that happen to be present, and
# `-mod=mod` silently rewriting go.mod instead of failing. `git status` stays
# clean the whole time. **git status cannot see this class of bug** — only a
# clean clone can.
#
# So: clone the committed HEAD (never the working tree), resolve the relative
# `replace` siblings by cloning THEIR committed HEADs too, and build with
# DEFAULT flags. Anything else re-creates the blind spot this guard exists to
# close.
#
# ⚠️ WHOSE committed HEAD — the one leak the paragraph above does not close
# ----------------------------------------------------------------------
# `git clone --local` checks out the SOURCE REPOSITORY'S CURRENTLY CHECKED-OUT
# BRANCH. Which branch a working tree is parked on is working-tree state, just
# like the stale artifacts and stray siblings above, and it survives the clone
# untouched — so the last leak is the one that decides which source code gets
# compiled. Measured 2026-08-28: 42 of this box's 82 repositories were sitting
# on a feature branch, and this sweep built those branches.
#
# That was invisible until 2026-08-28. It cost a real break: on 2026-08-12
# llm-bridge-server's `main` stopped compiling against llm-bridge's `main`,
# and this guard reported it `ok` for two days running because ~/repos/llm-bridge
# happened to be checked out on the branch that carried the missing field.
#
# What this script now does about it is RECORD, not judge: every clone writes
# its branch, its commit and whether that commit is the source's trunk into
# `resolved_refs` in the report, and the closing line says so out loud when any
# clone came off a non-default branch. Nothing is failed for it.
#
# Whether an off-trunk clone should be RED is deliberately still open, because
# it changes what a green here means — pinning siblings to their default branch
# would turn every legitimate in-flight branch into a red guard, which is the
# cry-wolf failure this file is careful about everywhere else. Recording it
# makes a green legible and makes two nights that disagree explainable, which
# is worth having on its own and is a prerequisite for deciding the rest.
# See noteboard card 59bb869d-8ce2-47ac-90f7-460784d5ae1e.
#
# What it runs, and what it deliberately does not
# -----------------------------------------------
#   go build ./...   compiles the package tree
#   go vet ./...     type-checks the TEST tree too, without executing it
#
# `go test ./...` is NOT part of the nightly gate (pass --with-tests to add it).
# vet already compiles test files, which is what catches this bug class.
#
# ⚠️ The second half of that rationale used to read "several repos' suites need
# live services or credentials, so gating on them would make the guard cry wolf
# nightly". That claim was never measured, and on 2026-08-08 it was, by running
# this guard with --with-tests across the whole fleet. It is FALSE, and it is
# still false — but the count moves, so the count is dated:
#
#   2026-08-08   70 of 71 repos pass `go test ./...` from a clean clone of HEAD (430s)
#   2026-08-31   71 of 75 repos pass `go test ./...` from a clean clone of HEAD (378s)
#
# ⚠️ Date the number and re-take it before quoting it. The 2026-08-08 line stood
# for three weeks and went stale while every tree it described stood still: nobody
# committed anything, but logstack's seedCorpus fixture is anchored to a wall-clock
# date and its corpus left the query window on 2026-08-11. A green repo turned red
# on its own, and in the direction that made this comment look safer than it was.
#
# Not one suite needs a live service or a credential. That half of the 2026-08-08
# finding still holds — re-run 2026-08-31, no repo failed for a missing service.
# Every candidate turned out to be a t.Skip on the unset env var (inber/agent,
# inber/conversation), a //go:build integration tag that `go test ./...` never
# selects at all (llm-bridge-hermes), an httptest fake, a port number asserted as a
# string literal (forge, permission-store, redact), or a test written to tolerate
# the service being absent (inber/server TestEventPublisherCreation).
#
# ⚠️ The `llm-bridge-hermes` entry in the list of candidates above needs
# re-reading, and the 360th pass corrected it here rather than leave it
# standing. It is true that the tag is never selected, and it is NOT a reason
# the suite is safe to gate on: it means those tests have never run. Measured
# 2026-08-22 over all 73 Go
# repositories under the root -- two hold test files a default run omits,
# llm-bridge-hermes (12 entry points behind `integration`) and llm-bridge-server
# (4 behind three tags) -- and when the 355th pass executed the four gated files
# for the first time, THREE WERE RED, one of them since the day it was written.
# So a green from this stage is a claim about the files it compiled. That is why
# --with-tests now records a scope line per repo; see repo_scope below.
#
# The four reds of 2026-08-31 are two different things, and only the first pair is
# a broken tree:
#
#   A repo that does not pass its own tests
#     argraphments   three tests assert on static/dist/index.html, which is
#                    gitignored and which nothing in the committed tree builds.
#                    The single red of 2026-08-08, still red.
#     logstack       TestGroupOmitsRowsUnlessRequested, the aged-out fixture above.
#                    Red on main since 2026-08-11. A repair exists on unmerged
#                    branches and not on main — noteboard todo
#                    97c448d9-1a96-415f-937a-517aa4f4baeb.
#
#   This guard's own flags, not the repo's fault
#     job-store      Both suites need `-tags sqlite_fts5` and say so in the failure
#     quote-store    message. The stages below pass no build tags, so `go test ./...`
#                    cannot open a database in either. Both are GREEN from a clean
#                    clone of HEAD once the tag is passed — measured 2026-08-31 at
#                    job-store 5bf43c3 and quote-store 5d0491c. Reading these two as
#                    broken trees is the mistake this paragraph exists to stop.
#                    Whether this sweep should honor a repo's declared tags is an
#                    open decision, not an oversight: noteboard todo
#                    31d3f545-2f47-4d87-ae81-fe9388880f23 states it, and this file
#                    already argues BOTH sides of it — "build with DEFAULT flags"
#                    above against "the repo's own build script is the contract"
#                    in the --node section below. Note
#                    232c36c3-b44d-42cf-b60b-0e7c431e1875 has the population: six
#                    repos here create FTS5 tables and the split is exactly the
#                    driver, cgo mattn/go-sqlite3 against pure-Go modernc.org.
#
# So "fix one repo and the cost of `stages+=(test)` by default is zero red repos" no
# longer holds. As measured 2026-08-31 the cost is two repos to repair plus a way for
# this script to learn a repo's build tags, which it has no notion of today. Whether
# to turn `test` on by default is the user's call and this comment does not make it.
#
# Tier 2: --smoke
# ---------------
# Compiling is necessary and not sufficient. A repo can build green and still
# ship a DEAD binary: Go 1.22+ `http.ServeMux` panics on a conflicting route
# pattern at REGISTRATION time, so a route collision is invisible to the
# compiler and fatal at boot. That is not hypothetical — it is what agent-store
# `3876e8e` did to llm-bridge-server, across a repo boundary, without either
# repo changing a line of the other's code.
#
# `--smoke` answers the next question: does the committed HEAD still BOOT and
# ANSWER? For every repo whose HEAD ships an executable `scripts/e2e-smoke.sh`,
# it clones that HEAD, resolves the same relative-`replace` siblings, and runs
# the smoke from inside the clean clone. The convention IS the registration —
# there is no service list to keep in sync with reality, because a list is one
# more thing that can silently drift out of date.
#
# Smokes run with HOME redirected into a scratch directory (see run_smoke).
# A smoke that forgets to override its DB path must not be able to open the
# LIVE database of the service it is testing — an audit that can damage what it
# audits is worse than no audit.
#
# Tier 1, the other half: --node
# ------------------------------
# Everything above walks `go.mod` and stops there, which left every TypeScript
# tree in the fleet unguarded — and they are a MORE plausible home for this bug
# class than the Go repos, not less.
#
# `file:../sibling` is npm's `replace ../sibling`, with the same blindness and
# one extra teeth: a Go sibling is compiled from source, but an npm sibling is
# consumed through its `main`/`exports` entry point, which is usually a BUILD
# ARTIFACT. If that artifact is gitignored and nothing rebuilds it, the consumer
# builds only on a machine where the sibling's output directory happens to
# already be lying around — the purest possible form of "works on my machine".
#
# That was not hypothetical either. kayushkin.com — the live site — could not be
# built from its committed source: it links `file:../miditab`, miditab's `dist/`
# is gitignored, and miditab had no `prepare` script, so the only reason the
# build ever worked was a stray `~/repos/miditab/dist` somebody had built by hand
# months earlier. deploy.sh runs `npm run build` and commits the bundle, so the
# served frontend was reproducible on exactly one computer in the world. Same
# shape as downloadstack's 3.5-month break, different language. Fixed in miditab
# (`prepare`), and this guard is what stops it coming back.
#
# So --node clones each package's committed HEAD, clones the committed HEADs of
# the siblings it links with `file:`, and runs the package's OWN declared build.
#
# Deliberately NOT run: a bolted-on `tsc --noEmit`. The conclusion stands; the
# reasoning below is the measured version, taken 2026-08-08.
#
# ⚠️ This paragraph used to read "Seven of the nine packages already run `tsc`
# inside their build script ... the two that do not (kayushkin.com,
# claude-squad) never adopted it, and kayushkin.com has a pre-existing type
# error". Three counts, none of them checked since. Measured against HEAD:
#
#   12 packages, not nine — the count this script's own report has printed as
#   `packages_total` for as long as the field has existed.
#   10 declare a build script; 8 of those run `tsc` inside it.
#   claude-squad/web was never an exception. Its build is `next build`, it
#   commits web/tsconfig.json, and web/next.config.ts sets no
#   `typescript.ignoreBuildErrors` — so Next type-checks it on every run here.
#   It adopted type-checking, it just spells it `next build`.
#   happy and llm-bridge/ts run no tsc, but both are already reported
#   `unguarded` and by name, for install-level reasons (pnpm absent; no
#   lockfile). Neither is silently counted as passing.
#
# So the claim reduced to ONE package — kayushkin.com, whose `vite build` does
# not type-check — and its "pre-existing type error" was exactly one error in
# one file: src/api/videos.ts(30,21), TS2344, VideoLibrary declared as an
# interface where jsonObject's constraint needs the implicit index signature
# only a type alias gets. Fixed in kayushkin.com eb0a357, which also declares
# `check: tsc --noEmit`.
#
# The right repair was the package adopting `check`, not this guard growing a
# flag: see the `check` stage below, whose whole argument is that a script the
# package DID adopt is what a guard should run. So every package that can be
# type-checked now is, through its own declared scripts, and a bolted-on
# `tsc --noEmit` would be redundant rather than merely unwelcome.
#   The repo's own build script is the contract; this runs THAT.
#
# The third stage, `artifact`, has no Go equivalent and is the reason this mode
# earns its keep. bridge-ui, dash and kayushkin.com all COMMIT their build
# output, and consumers serve it directly — so a committed bundle that no longer
# matches its committed source ships stale JS to real users, silently, with a
# clean `git status`. After building, this asserts the clean clone is UNCHANGED.
# The build is deterministic (verified: byte-identical across runs, and the
# committed hashes match), so any diff is real drift.
#
# The fourth stage, `check`, runs the package's own declared `check` script —
# and only where the package declares one. It is the SAME contract as `build`,
# not a widening of it: the paragraph above refuses a BOLTED-ON `tsc --noEmit`
# because the package never adopted it, and by that same rule a script the
# package DID adopt is exactly what this guard is supposed to run. `build` was
# never the principle; it was the only script anyone had declared when this mode
# was written.
#
# It exists because bridge-ui's assertions live nowhere else. Its whole test
# mechanism is `npm run check` (scripts/render-check.mjs, esbuild-bundled and run
# by node, so there is no framework to install), it covers the spend ceilings,
# SSE batching, the kanban poll, the shared harness store and the session
# deeplink — and until this stage existed NOTHING RAN IT. Its `build` is `tsc`,
# so the node guard proved the types compiled and not one assertion executed;
# the smoke guard saw no scripts/e2e-smoke.sh and correctly declared it
# uncovered. Every check in that file could have gone red and no report would
# have said so, which is the precise equivalence — a check that quietly does not
# run is indistinguishable from one that is passing — that this whole file
# exists to destroy.
#
# `check` and not `test`. ⚠️ This too used to rest on an uncounted plural —
# "several packages here declare one that needs a browser or a live service" —
# and it is the third time this file makes that move. Measured 2026-08-08:
# THREE of the twelve packages declare `test` at all. chat-core's is
# `vitest run`, miditab's is `node --test test/*.test.mjs`, and both run from a
# plain install; exactly ONE needs a browser, and it is the one the sentence
# named as its example (kayushkin.com's `playwright test`). None needs a live
# service. Better still, chat-core and miditab each declare `check` as literally
# `npm run test`, so this guard ALREADY runs both of them nightly and both are
# green — the two packages the plural was warning about are covered by the very
# stage the plural was defending.
#
# The conclusion survives anyway, on the one case that is real: gating on `test`
# would demand a browser this host does not run, so it would paint the guard red
# from day one — the `go test` decision above, again, and there the same hedge
# turned out to be false. State the number. `check` is this fleet's name for the
# assertions that run from a plain install, and adopting it is how a package
# opts in. Packages that declare none are listed in the report as
# `without_check`, the way --smoke lists `without_smoke`: an uncovered package
# is named, never silently counted as passing.
#
# Hygiene: --elf
# --------------
# Everything above asks whether the committed source is CORRECT. --elf asks a
# cheaper, orthogonal question: is a compiled BINARY committed into a source repo
# in the first place?
#
# On 2026-07-16 a `git ls-files | grep ELF` sweep of ~/repos found committed
# multi-MB Go build-artifact binaries in NINE repos — pure weight in every clone,
# and worse, they READ AS SOURCE: an agent grepping the tree trips over a 12 MB
# blob, and a `git rm --cached`-able dropping quietly bloats every checkout. In
# every case the live service runs its own `~/bin/<name>` artifact (deploy.sh
# builds to a temp path), so the repo-root binary is a stale dropping, never
# load-bearing. Seven were untracked by hand that night; the sweep was a human
# walking ~/repos with a pipeline, which is exactly the kind of thing that stops
# happening the moment nobody remembers to.
#
# So --elf DERIVES the finding from HEAD every night instead. For every git repo
# under ~/repos it reads each blob committed at HEAD (never the working tree — a
# binary staged only on someone's disk is not what a clone carries, and one
# `git rm`-ed from the tree but left on disk must not read as still-committed) and
# flags any whose first four bytes are the ELF magic \x7fELF. No allowlist: a repo
# that legitimately needs a committed binary is a real decision to make out loud
# when it happens, not a line to pre-bless here — same reason the port registry is
# derived from HEAD and never hand-maintained.
#
# It reads HEAD via `git cat-file --batch` (one process per repo, not per blob),
# so it needs no toolchain at all — not go, not node.
#
# Hygiene: --nul
# --------------
# --elf asks whether a file that was never source got committed. --nul asks the
# mirror question, and it is the worse one: is a file that IS source no longer
# readable as text?
#
# A single raw NUL byte makes the whole file binary to every content search on
# this box, and the failure is silent in the direction of "nothing here":
#
#   - `file(1)` reports it as `data`, not as source.
#   - The `grep` every agent here runs is a ugrep wrapper invoked with `-I`
#     (skip binary files). `grep -c import` on the offending file returned
#     NOTHING and exit 1, while `command grep -c` on the same file found 3
#     matches. No error, no warning, not even ugrep's own "binary file matches".
#   - `git` cannot diff it: the fix commit's stat line reads `Bin 5112 -> 6141`.
#
# So a search that returns zero because the file is binary is indistinguishable
# from one that returns zero because the pattern is absent, and every fleet
# census in this backlog phrased as "measured: grep found N" silently excluded
# such a file. It is not theoretical: it hit the sweep that found it, whose own
# ranking was a grep count that could not see the file it most needed.
#
# Two files on this box had carried one for weeks — `chat-core`'s
# `src/reduce/otelDedup.ts` since 2026-07-27 and `bridge-ui`'s
# `src/components/chat/signalData.ts` since 2026-07-31 — both as composite-key
# separators written as a literal byte instead of the `\u0000` escape. Each got
# its own in-repo scan when it was fixed. This mode is the fleet-wide one, so
# that a THIRD file is caught the night it lands rather than three weeks later.
#
# Scoped to SOURCE extensions (see SOURCE_EXTENSIONS below), because a NUL in a
# .png is not a defect and a committed compiled binary is already --elf's job.
#
# Generated output (node_modules/, dist/, vendor/) is scanned but reported
# SEPARATELY rather than failed: a minified bundle carrying a NUL is a true
# observation, but the fix for it is always upstream in the source file that
# produced it, and a guard that is permanently red for something outside its
# remit is a guard people learn to ignore. Named rather than dropped, which is
# this family's house rule for every exclusion — see the coverage identity.
#
# Configuration: --settings
# -------------------------
# A Go service here declares every environment variable it reads as an
# llm-bridge `servicesettings.Definition`, and the /settings page draws the
# service from those declarations. A read that bypasses them is a setting the
# page cannot show and the registry cannot refuse, so each converted repo carries
# a test that walks its own source and fails on any `os.Getenv` the declarations
# do not name — `TestEveryEnvironmentVariable…IsDeclared`.
#
# That test only runs when somebody runs `go test`, and nothing here does: the
# build guard stops at vet. So a converted service can gain an undeclared read
# and every nightly guard stays green. --settings closes that. For every Go repo
# whose committed non-test source imports servicesettings, it runs exactly the
# scan tests from a clean clone of HEAD, siblings resolved as for --build, and
# fails the repo when:
#   - HEAD imports the library but declares no scan test (the library is used
#     and nothing holds the reads to it), or
#   - a scan test fails, or
#   - fewer scan tests pass than HEAD declares — one in a package `./...` does
#     not reach, or behind a build tag, or skipped, is a scan that did not run.
#
# A Go repo that does not import the library is not failed: the conversion is
# still going on, and a guard that is red until it ends is a guard people learn
# to ignore. It is named in `without_servicesettings`, with whether it ships a
# `package main`, so the services still reading the environment on their own are
# listed every night instead of forgotten.
#
# Consumed by scripts/repo-build-audit-status.sh, scripts/repo-smoke-status.sh,
# scripts/repo-node-status.sh, scripts/repo-elf-status.sh,
# scripts/repo-nul-status.sh and scripts/repo-settings-status.sh, which
# healthcheck polls.

set -uo pipefail

# Every repository-discovery loop below globs "$REPOS_DIR"/*/. Without nullglob,
# a root with no subdirectories does not expand to nothing — bash passes the
# PATTERN through as if it were a directory name, and the sweep goes on to
# classify a repository literally called `*`. That is not the empty-root curio it
# looks like: `repos_total` is the denominator every reader prints, and it was
# counting a directory that does not exist. Measured on an empty root before this
# line existed: --elf reported repos_total=1, unguarded=1, results[0].repo == "*".
#
# --build and --smoke escaped only because their first act on a candidate is
# `[ -f "$path/go.mod" ]`, which the literal happens to fail. That is correct by
# accident, not by intent, and the accident is one reordered line from ending —
# --elf counts before it checks, which is exactly how --elf broke. (--node is
# immune for a different and sturdier reason: it counts PACKAGES emitted from
# `git ls-tree`, not directories, so a path that does not exist yields no rows.
# Measured — with this line removed and node's git guard deleted too, node still
# reported zero while --elf reported `*`.)
# So this is set once, globally, rather than at the four loops: the guarantee
# wanted is about discovery as a whole, and a per-loop fix leaves the next loop
# somebody adds carrying the same defect.
#
# Safe here: the only other unquoted `*` in this file are `${row%%*}`-style
# parameter expansions and a python starred-unpack, none of which are pathname
# expansion. Pinned by the `empty:` cases in repo-guard-selftest.sh.
shopt -s nullglob

MODE=build

REPOS_DIR="${REPOS_DIR:-$HOME/repos}"
STATE_DIR="${STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/repo-build-audit}"
# The scope module --with-tests calls per repo. Overridable so a checkout elsewhere
# can point at its own copy; when it is absent the report records UNSTATED per repo
# rather than going quiet, because a missing scope and a clean scope must not read
# alike. It lives outside this repository, which is why the absence has a name.
SCOPE_MODULE="${SCOPE_MODULE:-$HOME/.nightly-shared/compiled_here.py}"
WORK_ROOT="${WORK_ROOT:-$(mktemp -d /tmp/repo-build-audit.XXXXXX)}"
# Where provision() records the ref each clone actually resolved to. It cannot
# be a shell variable: provision runs inside `$(...)`, so every assignment it
# makes dies with the subshell. A file survives.
RESOLVED_REFS_FILE="$WORK_ROOT/resolved-refs.tsv"
STAGE_TIMEOUT="${STAGE_TIMEOUT:-600}"
SMOKE_TIMEOUT="${SMOKE_TIMEOUT:-180}"
WITH_TESTS=0
ONLY=""

while [ $# -gt 0 ]; do
  case "$1" in
    --smoke) MODE=smoke ;;
    --node) MODE=node ;;
    --elf) MODE=elf ;;
    --nul) MODE=nul ;;
    --settings) MODE=settings ;;
    --with-tests) WITH_TESTS=1 ;;
    --only) ONLY="${2:-}"; shift ;;
    --help|-h)
      # Print the header comment down to the line before the "Tier 2" section.
      # Found rather than counted: the rationale above carries a dated measurement
      # that gets rewritten whenever the sweep is re-taken, and a fixed line range
      # starts cutting mid-sentence the first time that block grows. The old
      # `2,60p` already did — it stopped four lines into Tier 2, mid-sentence.
      awk 'NR==1 {next} /^# Tier 2: --smoke$/ {exit} {print}' "$0"; exit 0 ;;
    *) echo "unknown flag: $1" >&2; exit 2 ;;
  esac
  shift
done

# Each mode owns its own report. They run as separate scheduler jobs, and two
# jobs writing one file would race and clobber each other's verdict.
#
# (The todo that asked for --node suggested folding its results into report.json
# so the existing repo-build-guard check would cover both for free. It cannot:
# that is the race above, and npm ci across the frontends is minutes where the Go
# sweep is ~100s, so they cannot share a scheduler job under the 5-minute timeout
# either. Own report, own check, own job — the shape --smoke already established.)
case "$MODE" in
  smoke) REPORT="${REPORT:-$STATE_DIR/smoke-report.json}" ;;
  node)  REPORT="${REPORT:-$STATE_DIR/node-report.json}" ;;
  elf)   REPORT="${REPORT:-$STATE_DIR/elf-report.json}" ;;
  nul)   REPORT="${REPORT:-$STATE_DIR/nul-report.json}" ;;
  settings) REPORT="${REPORT:-$STATE_DIR/settings-report.json}" ;;
  *)     REPORT="${REPORT:-$STATE_DIR/report.json}" ;;
esac

mkdir -p "$STATE_DIR"
trap 'rm -rf "$WORK_ROOT"' EXIT

started_at=$(date --iso-8601=seconds)
start_epoch=$(date +%s)

# write_aborted_report <reason> — leave a report saying the sweep did not happen.
#
# Exiting before the sweep used to leave the PREVIOUS night's report on disk,
# untouched, and the repo-*-status.sh checks read that file. So a run that
# checked nothing at all went on reporting "ok: 61/61 binaries boot and answer"
# for another 36 hours, until the staleness clause finally tripped — the exact
# equivalence this guard was written to destroy, reproduced by the guard's own
# abort paths. It has bitten twice: a missing toolchain (the reason the mise
# block above exists) and, on 2026-08-01, a port collision that a stray worktree
# manufactured.
#
# A refusal to run is a verdict and gets written down like one. The counts are
# zero and `aborted` carries the reason, so a check says what went wrong the same
# morning instead of a generic STALE the following afternoon.
#
# Defined here, above the toolchain gate, because that gate is one of its callers.
write_aborted_report() {
  STARTED_AT="$started_at" MODE="$MODE" REASON="$1" REPORT="$REPORT" ONLY="$ONLY" python3 -c '
import json, os
with open(os.environ["REPORT"], "w") as fh:
    json.dump({
        "mode": os.environ["MODE"],
        "only": os.environ["ONLY"],
        "generated_at": os.environ["STARTED_AT"],
        "aborted": os.environ["REASON"],
        "duration_seconds": 0,
        "repos_total": 0, "ok": 0, "failed": 0,
        "failures": [], "results": [],
    }, fh, indent=2)
    fh.write("\n")
'
  echo "report: $REPORT (sweep aborted)"
}

# Put the REAL go toolchain on PATH, not mise's shim.
#
# Two distinct failures hide here. The scheduler runs this from a systemd unit
# whose Environment sets only NATS_URL/SCHEDULER_PORT/HOME — no PATH at all — so
# go is not found and the guard dies every night with "go: not found", which the
# status check would then report as a STALE report rather than a broken build.
#
# But fixing that by prepending mise's shims is worse than useless: a shim re-reads
# mise config from the current working directory, and every clean clone lands on a
# fresh /tmp path that mise does not trust, so the shim REFUSES to exec go and the
# repo gets reported broken for a reason that has nothing to do with its code.
# kayushkin.com ships a mise.toml and failed exactly this way. Worse, it is
# invisible interactively, where a mise-activated shell already has the real binary
# on PATH — so the guard would pass by hand and fail nightly.
#
# Ask mise for the real toolchain binary and prepend THAT, shadowing any shim, so
# an interactive run and the nightly run resolve the same go. Falls back to whatever
# go is on PATH when mise is absent (e.g. a checkout on another host).
#
# node is resolved exactly the same way, and needs it MORE: there is no
# /usr/bin/node on this host at all, so node and npm exist only under mise. A
# --node run from the scheduler's empty Environment would otherwise die with
# "npm: not found" every night — and repo-node-status.sh would report that as a
# STALE report rather than a broken build, which is the quiet failure this whole
# script exists to prevent.
MISE_BIN="${MISE_BIN:-$HOME/.local/bin/mise}"
if [ -x "$MISE_BIN" ]; then
  for tool in go node; do
    real="$("$MISE_BIN" which "$tool" 2>/dev/null)"
    [ -n "$real" ] && export PATH="$(dirname "$real"):$PATH"
  done
fi
# --elf and --nul read committed blobs with git alone, so they need no language
# toolchain.
if [ "$MODE" = "node" ]; then
  if ! command -v npm >/dev/null 2>&1; then
    echo "FATAL: npm is not on PATH — cannot audit anything" >&2
    write_aborted_report "npm is not on PATH — no toolchain, nothing was audited"
    exit 2
  fi
elif [ "$MODE" != "elf" ] && [ "$MODE" != "nul" ] && ! command -v go >/dev/null 2>&1; then
  echo "FATAL: go is not on PATH — cannot audit anything" >&2
  write_aborted_report "go is not on PATH — no toolchain, nothing was audited"
  exit 2
fi

# Default flags, deliberately. GOFLAGS could carry -mod=mod from the ambient
# environment, which masks go.mod drift by fixing it in place; GOWORK could
# paper over a missing dependency the same way a stray sibling directory does.
# Both are exactly the "it builds on my machine" mechanisms this guard defeats.
export GOFLAGS=
export GOWORK=off
export CGO_ENABLED="${CGO_ENABLED:-1}"

# default_branch_of <repo_dir> — the branch this repository treats as its trunk.
#
# Asked of the SOURCE repository, never of the clone: a `git clone --local`
# creates a local branch only for the ref it checked out, so the clone of a repo
# parked on a feature branch has no local `main` to compare against at all.
#
# Order: what origin says, then the conventional names. If none of them resolve
# the answer is EMPTY and stays empty — a guessed trunk would make every
# comparison below silently meaningless, which is the failure this whole change
# exists to remove.
default_branch_of() {
  local src="$1" d candidate
  d=$(git -C "$src" symbolic-ref --quiet --short refs/remotes/origin/HEAD 2>/dev/null)
  d="${d#origin/}"
  if [ -z "$d" ]; then
    for candidate in main master; do
      if git -C "$src" rev-parse --verify --quiet "refs/heads/$candidate" >/dev/null 2>&1; then
        d="$candidate"; break
      fi
    done
  fi
  printf '%s' "$d"
}

# record_resolved_ref <name> <src> <clone_dir> — write down WHICH SOURCE the
# clone we are about to build actually holds.
#
# `git clone --local` checks out the source repository's currently checked-out
# branch. That is working-tree state, exactly like the stale artifacts and stray
# siblings this guard was written to defeat, and it survives the clone untouched
# — so the one leak left open is the one that decides which source code gets
# compiled. On 2026-08-28, 42 of this box's 82 repositories were parked on a
# feature branch.
#
# This records; it does not judge. A repo built from a feature branch is not
# failed here, because whether that should be red is a question about what the
# guard MEANS and it belongs to whoever owns the guard. What was never available
# before is the fact itself: a green said "this repo builds from its committed
# source" while meaning "this repo built against whatever was checked out at
# 03:00", and two runs a night apart could disagree with no commit in between.
#
# on_default compares COMMITS, not branch names. A feature branch sitting at the
# same commit as the trunk compiled the trunk's code, and calling that a
# divergence would cry wolf on a repo where nothing is wrong.
record_resolved_ref() {
  local name="$1" src="$2" clone="$3"
  local branch commit default_branch default_commit on_default
  branch=$(git -C "$clone" branch --show-current 2>/dev/null)
  commit=$(git -C "$clone" rev-parse HEAD 2>/dev/null)
  default_branch=$(default_branch_of "$src")
  if [ -n "$default_branch" ]; then
    default_commit=$(git -C "$src" rev-parse --verify --quiet "refs/heads/$default_branch" 2>/dev/null)
  else
    default_commit=""
  fi
  # Three states, and the third is not the second. "unknown" means this script
  # could not find a trunk to compare against, which is a gap in the RECORD;
  # reporting it as "no" would claim a divergence nobody measured.
  if [ -z "$default_commit" ] || [ -z "$commit" ]; then
    on_default="unknown"
  elif [ "$commit" = "$default_commit" ]; then
    on_default="yes"
  else
    on_default="no"
  fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\n' \
    "$name" "$branch" "$commit" "$default_branch" "$default_commit" "$on_default" \
    >> "$RESOLVED_REFS_FILE"
}

# provision <name> <dest_parent> — materialise a repo at its committed HEAD.
# Prints "clone" if it came from a commit, "copy" if the repo is not under git
# and we had to fall back to its working tree (a weaker guarantee — the caller
# records that as "degraded", never as a pass).
provision() {
  # Assign separately: bash expands every word of a `local` line before it
  # performs any of the assignments, so `local name="$1" src="$REPOS_DIR/$name"`
  # would resolve $name against the CALLER's scope, silently cloning the wrong
  # repo into the right directory name.
  local name="$1"
  local parent="$2"
  local src="$REPOS_DIR/$name"
  [ -d "$parent/$name" ] && { echo "cached"; return 0; }
  [ -d "$src" ] || { echo "missing"; return 1; }
  if git -C "$src" rev-parse --git-dir >/dev/null 2>&1; then
    git clone --quiet --local "$src" "$parent/$name" >/dev/null 2>&1 || { echo "clone-failed"; return 1; }
    record_resolved_ref "$name" "$src" "$parent/$name"
    echo "clone"
  else
    # Not a git repo (e.g. tool-store) — there is no committed HEAD to clone.
    cp -a "$src" "$parent/$name" || { echo "copy-failed"; return 1; }
    rm -rf "$parent/$name/node_modules"
    # Recorded too, so the ref list accounts for every repo this sweep
    # materialised rather than only the ones it could name a ref for. A distinct
    # value, because "there is no commit anywhere" is a different fact from
    # "there is a commit and no trunk to compare it to".
    printf '%s\t%s\t%s\t%s\t%s\t%s\n' "$name" "" "" "" "" "no-commit" >> "$RESOLVED_REFS_FILE"
    echo "copy"
  fi
}

# resolve_replaces <repo_dir> <workspace> — clone/copy every sibling named in a
# relative replace directive, recursively (a sibling has siblings of its own).
# Echoes the names of any siblings that had to be copied from a working tree.
resolve_replaces() {
  local dir="$1" ws="$2" sib
  local -a siblings
  mapfile -t siblings < <(
    cd "$dir" && go mod edit -json 2>/dev/null |
      python3 -c '
import json,sys
try: mod = json.load(sys.stdin)
except Exception: sys.exit(0)
for r in mod.get("Replace") or []:
    p = (r.get("New") or {}).get("Path","")
    if p.startswith("../"):
        print(p[3:].strip("/"))
'
  )
  for sib in "${siblings[@]}"; do
    [ -n "$sib" ] || continue
    local how
    how=$(provision "$sib" "$ws")
    case "$how" in
      copy) echo "$sib" ;;              # degraded: working tree, not a commit
      cached) continue ;;               # already provisioned; don't recurse twice
      clone) ;;
      *) echo "!$sib" ;;                # unresolvable
    esac
    [ -d "$ws/$sib" ] && resolve_replaces "$ws/$sib" "$ws"
  done
}

run_stage() {  # run_stage <dir> <stage...> ; captures output into STAGE_OUT
  local dir="$1"; shift
  STAGE_OUT=$(cd "$dir" && timeout "$STAGE_TIMEOUT" nice -n 10 "$@" 2>&1)
  return $?
}

# repo_go_tags <dir> — which build tags does this repository declare it needs?
#
# Some repositories here do not compile to a working binary under a bare
# `go build`. job-store and quote-store both link mattn/go-sqlite3 and both
# create FTS5 virtual tables; in that driver FTS5 is an opt-in cgo feature, so
# without `-tags sqlite_fts5` the tree builds clean, vets clean, and then every
# test that opens a store dies at run time with "no such module: fts5".
#
# That is why this guard could not see it. `go build` and `go vet` are BOTH
# green for those repos untagged — measured, not assumed — because the tag
# changes a linked C library's capability rather than which files compile. No
# file is excluded, so there is nothing for a file-set check to notice.
#
# The tag is read from the repo's own Makefile rather than from a list kept
# here. The repository is the single source of truth for how it must be built:
# a list in this script would be a second copy that goes stale the first time a
# repo adds a tag, and it would silently build the wrong thing rather than say
# so. Both affected repos already declare `GO_TAGS := sqlite_fts5`, and they
# are the only two repos in the fleet that declare GO_TAGS at all.
#
# Deliberately NOT evaluated with `make`: running a Makefile from the guard
# would execute whatever that repo's file happens to do. This reads the literal
# assignment only, and REFUSES a value it cannot read literally rather than
# guessing at it — a wrong tag builds the wrong thing and still reports green,
# which is the failure this whole function exists to remove.
#
# It sets two globals rather than printing, because the caller needs BOTH
# answers, and a command substitution would run this in a subshell where the
# second one dies unread. `$(repo_go_tags ...)` is exactly the shape that loses
# a refusal — written that way first, and `set -u` is what caught it.
#
#   REPO_GO_TAGS         the tags to build with, empty for the normal case
#   GO_TAGS_UNREADABLE   the raw value, when it is declared but not literal
repo_go_tags() {  # repo_go_tags <dir>
  local dir="$1" line value
  REPO_GO_TAGS=""
  GO_TAGS_UNREADABLE=""
  [ -f "$dir/Makefile" ] || return 0
  line=$(grep -m1 -E '^[[:space:]]*GO_TAGS[[:space:]]*[:?]?=' "$dir/Makefile") || return 0
  value=${line#*=}
  value=$(printf '%s' "$value" | sed 's/#.*$//' | xargs)   # strip comment + trim
  [ -n "$value" ] || return 0
  # A value naming a make variable, a shell expansion or a command cannot be
  # read literally. Say so; do not pass a half-expanded string to the compiler.
  case "$value" in
    *'$('*|*'${'*|*'`'*)
      GO_TAGS_UNREADABLE="$value"
      return 0 ;;
  esac
  REPO_GO_TAGS="$value"
}

# The go caches live under the real HOME. Resolve them ONCE, before any smoke
# runs, so that redirecting HOME below cannot make every smoke re-download the
# whole module graph from the network — which would turn a nightly guard into a
# nightly outbound-traffic burst that fails whenever the proxy hiccups.
if command -v go >/dev/null 2>&1; then
  REAL_GOCACHE="$(go env GOCACHE)"
  REAL_GOMODCACHE="$(go env GOMODCACHE)"
  REAL_GOPATH="$(go env GOPATH)"
else
  REAL_GOCACHE=""; REAL_GOMODCACHE=""; REAL_GOPATH=""
fi

# smoke_status <repo_src> — is there a smoke to run, and can it actually run?
#   yes         HEAD ships scripts/e2e-smoke.sh, mode 100755
#   not-exec    HEAD ships it, but not executable — a FAILURE, see below
#   none        HEAD does not ship one
#
# Checked against HEAD, not the working tree, for the same reason the build is:
# a smoke that exists only on someone's disk guards nothing.
#
# not-exec is a hard failure rather than a skip. A non-executable smoke silently
# does not run, and a guard that silently does not run is indistinguishable from
# a guard that is passing — the precise equivalence that let a broken tree ship
# for three and a half months.
smoke_status() {
  local src="$1" line
  line=$(git -C "$src" ls-tree HEAD -- scripts/e2e-smoke.sh 2>/dev/null)
  [ -n "$line" ] || { echo none; return; }
  case "$line" in
    100755*) echo yes ;;
    *)       echo not-exec ;;
  esac
}

# is_linked_worktree lives in lib/git-worktree.sh — `fleet-suffix-cut-scan.sh` asks
# the same question and there must be one answer to it. The reasoning that used to
# sit here, including the 2026-08-01 incident, moved with the function.
. "$(dirname "${BASH_SOURCE[0]}")/lib/git-worktree.sh"

# check_port_collisions — no two smokes may declare the same default port.
#
# Smokes run SERIALLY, and for a long time that was taken to mean sharing a port
# was harmless. It is not. `kill` + `wait` reaps the process, but the kernel does
# not hand the listening socket back instantly — so the next smoke to bind the
# SAME number can lose the race and die with "address already in use". The result
# is a guard that fails a repo whose tree is perfectly fine, intermittently, at
# 03:30, which is precisely the kind of red that people learn to ignore.
#
# It happened: three separate batches of smokes were written months apart, each
# author picking port numbers from a hand-maintained list in a note, and the list
# went stale. Nine repos ended up sharing five ports before anything went red.
#
# So the registry is DERIVED from the smokes themselves rather than maintained by
# hand — the same reason the guard discovers smokes by convention instead of from
# a service list. A note can drift from reality; this cannot. Any two smokes that
# claim one port is a hard failure of the guard, reported before a single smoke
# runs, because the alternative is a flake that looks like a real regression.
#
# Read from HEAD, not the working tree, for the same reason everything else here
# is: the guard clones HEAD and runs THAT. A port fix sitting uncommitted on
# someone's disk would make this check pass while the clones still collide —
# the check would be guarding a file that never runs.
#
# Matches the established shape: `VAR="${E2E_SOMETHING:-19123}"`.
check_port_collisions() {
  local path name dupes
  dupes=$(
    for path in "$REPOS_DIR"/*/; do
      name=$(basename "$path")
      git -C "$path" rev-parse --git-dir >/dev/null 2>&1 || continue
      is_linked_worktree "$path" && continue
      git -C "$path" show HEAD:scripts/e2e-smoke.sh 2>/dev/null |
        grep -oE '^[A-Z_]+="\$\{E2E_[A-Z_]+:-[0-9]{4,5}\}"' |
        while IFS= read -r line; do
          printf '%s\t%s(%s)\n' "$(expr "$line" : '.*:-\([0-9]*\)}')" "$name" "${line%%=*}"
        done
    done | sort -n | awk -F'\t' '
      { owners[$1] = owners[$1] $2 " "; n[$1]++ }
      END { for (p in n) if (n[p] > 1) printf "  port %s claimed by: %s\n", p, owners[p] }
    ' | sort
  )
  [ -z "$dupes" ] && return 0
  echo "FAIL: two or more smokes declare the same default port." >&2
  echo "$dupes" >&2
  echo "" >&2
  echo "Smokes run serially, but a killed server does not release its listening" >&2
  echo "socket instantly — a shared port makes the guard fail intermittently on a" >&2
  echo "repo whose tree is fine. Give each smoke its own number." >&2
  return 1
}

# Every directory under the repos root, counted before any filter runs. This is
# the denominator the coverage accounting below closes against; `repos_total` is
# what SURVIVED the filters, which is a different and much smaller number.
#
# The gap is wide, and most of it is not projects at all: ~/repos now holds
# throwaway `-wt-` git worktrees next to the real repos, and those leave first.
#
# Measured 2026-08-17: 109 directories, 27 of them linked worktrees, leaving 82
# real directories, of which --build judges 72 and --smoke 62. Read that as a
# reading taken on a date, not a standing fact — re-take it from this sweep's own
# report, which publishes directories_scanned, worktrees and repos_total.
# (Measured 2026-08-08 it was 81 directories, 71 and 61.)
#
# The point survives whatever the numbers do: before this line the excluded
# directories left no trace anywhere in the report, so `ok: 71/71 repos build
# from a clean clone of HEAD` was the whole story a reader ever got — see the
# exclusion lists at the report writer for why that matters.
directories_scanned=0
for path in "$REPOS_DIR"/*/; do
  directories_scanned=$((directories_scanned + 1))
done

# Find the linked worktrees once, so every pass skips the same set and the report
# can name them. A skipped worktree is announced, not swallowed: this guard's
# whole premise is that a check which quietly does not run is indistinguishable
# from one that is passing, and that applies to its own coverage as much as to a
# repo's. The repository behind each worktree is still swept, on its own path.
linked_worktrees=()   # "<dir name>\t<repository path>"
for path in "$REPOS_DIR"/*/; do
  git -C "$path" rev-parse --git-dir >/dev/null 2>&1 || continue
  is_linked_worktree "$path" || continue
  linked_worktrees+=("$(basename "$path")	$(git -C "$path" worktree list --porcelain 2>/dev/null |
                        awk '/^worktree /{print $2; exit}')")
done
for row in ${linked_worktrees+"${linked_worktrees[@]}"}; do
  echo "WORKTREE  ${row%%	*} (linked worktree of ${row#*	} — swept there, not counted here)"
done

# run_smoke <repo_dir> <scratch> — run the repo's own smoke from the clean clone.
#
# HOME points at a scratch directory that is thrown away afterwards. Every
# service here defaults its SQLite path to something under $HOME, so a smoke
# that forgets to override that path would otherwise open — and write to — the
# LIVE database of the very service it is testing, nightly, unattended. With
# HOME redirected, the worst such a bug can do is create a stray file in a temp
# directory. The go caches are passed through explicitly (above) because they
# are the one thing under HOME that a build legitimately needs.
run_smoke() {
  local dir="$1" scratch="$2"
  mkdir -p "$scratch/home"
  STAGE_OUT=$(cd "$dir" && timeout "$SMOKE_TIMEOUT" nice -n 10 \
    env \
      HOME="$scratch/home" \
      XDG_CONFIG_HOME="$scratch/home/.config" \
      XDG_STATE_HOME="$scratch/home/.local/state" \
      XDG_DATA_HOME="$scratch/home/.local/share" \
      XDG_CACHE_HOME="$scratch/home/.cache" \
      GOCACHE="$REAL_GOCACHE" \
      GOMODCACHE="$REAL_GOMODCACHE" \
      GOPATH="$REAL_GOPATH" \
      GOFLAGS= GOWORK=off \
      PATH="$PATH" \
      ./scripts/e2e-smoke.sh 2>&1)
  return $?
}

# list_node_packages — every package.json COMMITTED at HEAD, at the repo root or
# one directory down (dash/, … but also argraphments/frontend/, llm-bridge/ts/,
# claude-squad/web/), or two down where no package.json sits above it
# (llm-bridge-server's ui/bridge-ui and ui/chat-core, whose standalone repos were
# archived on 2026-12-10). Prints "<repo>\t<subdir>", subdir empty at the root.
#
# Asked of HEAD rather than the working tree, like everything else here: a
# package.json that exists only on someone's disk is not something a fresh clone
# would ever build. Depth is capped at 2 subdirectories so the types-only
# packages deeper in a tree (llm-bridge-server's internal/<store>/ts) are reached
# only as `file:` links of the packages that use them. Two down is skipped under
# a package.json: that is a monorepo (happy's packages/*), and its root install
# is what builds those.
list_node_packages() {
  local path name
  for path in "$REPOS_DIR"/*/; do
    name=$(basename "$path")
    git -C "$path" rev-parse --git-dir >/dev/null 2>&1 || continue
    is_linked_worktree "$path" && continue
    git -C "$path" ls-tree -r HEAD --name-only 2>/dev/null |
      grep -E '^([^/]+/){0,2}package\.json$' |
      awk -F/ '
        { committed[$0] = 1; listed[NR] = $0 }
        END {
          for (line = 1; line <= NR; line++) {
            if (split(listed[line], part, "/") == 3 &&
                (("package.json" in committed) || ((part[1] "/package.json") in committed))) continue
            print listed[line]
          }
        }' |
      while IFS= read -r rel; do
        printf '%s\t%s\n' "$name" "$(dirname "$rel" | sed 's/^\.$//')"
      done
  done
}

# lockfile_at_head <repo> <subdir> — which package manager does the COMMITTED
# tree declare? Echoes "npm", "pnpm", "yarn" or "none".
#
# The lockfile is the declaration, not package.json's packageManager field: the
# lockfile is what `npm ci` refuses to proceed without, and refusing is the point
# — `npm ci` fails when the lockfile disagrees with package.json, which is
# exactly the drift we are hunting. `npm install` would quietly reconcile them
# and hide it, the same way `-mod=mod` hides go.mod drift.
lockfile_at_head() {
  local repo="$1" sub="$2" prefix="" f
  [ -n "$sub" ] && prefix="$sub/"
  for f in "package-lock.json npm" "pnpm-lock.yaml pnpm" "yarn.lock yarn"; do
    set -- $f
    if git -C "$REPOS_DIR/$repo" ls-tree HEAD --name-only -- "$prefix$1" 2>/dev/null | grep -q .; then
      echo "$2"; return
    fi
  done
  echo none
}

# claim_package_install <pkg_dir> <workspace> — true the first time a package
# directory is claimed for installing in this workspace, false after. mkdir is
# the claim because it is atomic and leaves a mark a later call can see; a shell
# variable would die in the $(...) subshell resolve_file_deps runs in.
claim_package_install() {
  local dir="$1" ws="$2" key
  key=${dir#"$ws"/}
  key=${key//\//%}
  mkdir -p "$ws/.package-install-claims"
  mkdir "$ws/.package-install-claims/$key" 2>/dev/null
}

# resolve_file_deps <pkg_dir> <workspace> — clone the committed HEAD of every
# sibling REPO reached through a `file:`/`link:` dependency, recursively.
#
# This is resolve_replaces for npm, and the workspace mirrors ~/repos for the
# same reason: `file:../bridge-ui` is resolved by npm relative to the package
# directory, so with the consumer at $ws/dash the link lands on $ws/bridge-ui —
# the sibling's CLEAN CLONE, never a working tree. Targets can point inside a
# repo (`file:../llm-bridge/ts`), so the first path segment under $ws is the repo
# to provision and the rest is just a directory within it.
#
# A provisioned sibling is CLONED AND INSTALLED, but never BUILT. That line is
# the whole discrimination this mode performs, and both halves are load-bearing:
#
#   Installed, because a linked package is resolved through its REAL path. Vite
#   follows the symlink to $ws/bridge-ui/dist/*.js and then walks up from THERE
#   looking for node_modules — so it never sees the consumer tree, even though
#   npm correctly hoisted @xterm/xterm into it. The sibling needs its own
#   node_modules, which is exactly why the fleet workflow says to build the
#   library first and the consumers second. Cloning without installing would
#   report dash broken when it is fine.
#
#   Never built, because `npm ci` runs a linked package's `prepare` script, and
#   `prepare` is precisely npm-for-"produce my entry point before anyone consumes
#   me". A sibling that declares one produces its artifact from its committed
#   source; a sibling that does not, cannot — and that is a real defect in the
#   sibling, not a gap in the guard. Running `npm run build` on siblings by hand
#   would have turned kayushkin.com green while it remained unbuildable by anyone
#   without a stale miditab/dist lying around. A guard that repairs the tree
#   before judging it is not a guard.
resolve_file_deps() {
  local dir="$1" ws="$2" rel target sibrepo
  [ -f "$dir/package.json" ] || return 0
  local -a targets
  mapfile -t targets < <(
    python3 -c '
import json, sys
try:
    with open(sys.argv[1]) as fh:
        pkg = json.load(fh)
except Exception:
    sys.exit(0)
deps = {}
for section in ("dependencies", "devDependencies", "optionalDependencies"):
    deps.update(pkg.get(section) or {})
for spec in deps.values():
    if isinstance(spec, str):
        for scheme in ("file:", "link:"):
            if spec.startswith(scheme):
                print(spec[len(scheme):])
' "$dir/package.json"
  )
  for rel in "${targets[@]}"; do
    [ -n "$rel" ] || continue
    target=$(realpath -m "$dir/$rel")
    case "$target" in
      "$ws"/*) ;;
      # A file: dep pointing outside the workspace cannot be satisfied from any
      # committed HEAD. Say so instead of silently linking the real ~/repos tree.
      *) echo "!$rel"; continue ;;
    esac
    sibrepo=${target#"$ws"/}
    sibrepo=${sibrepo%%/*}
    local how
    how=$(provision "$sibrepo" "$ws")
    case "$how" in
      cached) ;;                          # cloned already; the package may not be installed yet
      clone) ;;
      copy) echo "$sibrepo" ;;            # degraded: working tree, not a commit
      *) echo "!$sibrepo"; continue ;;
    esac
    # Each linked PACKAGE is installed once, not each repo. A repo cloned already
    # can still hold a package nobody installed: llm-bridge-server's ui/bridge-ui
    # links ../chat-core, a folder of its own repo, and a clone-level `cached`
    # here once skipped it: bridge-ui's install then ran chat-core's `prepare`
    # with no node_modules of chat-core's own, and failed on a missing tsc (127).
    # The claim also ends a cycle, as `cached` did.
    claim_package_install "$target" "$ws" || continue
    # The sibling's OWN siblings first, and only then its install. `npm ci` runs
    # the sibling's `prepare`, and a `prepare` that compiles (bridge-ui's is
    # `tsc`) needs the packages it links with `file:` to be there already. The
    # top-level package gets exactly this order from the caller, so a nested
    # sibling must too — otherwise one commit of bridge-ui is OK when swept as a
    # package and `sibling`-red when reached through dash, and the red names a
    # lockfile that is fine. This provisions in dependency order; it builds
    # nothing by hand, so the header's line still holds. A cycle ends at
    # `cached` above.
    resolve_file_deps "$target" "$ws"
    # Install the sibling from ITS committed lockfile. Not `npm run build` — see
    # the header above; that distinction is the point of this mode.
    #
    # The result is REPORTED AS A TOKEN on stdout, not assigned to a variable:
    # this function is called inside $(...), which is a subshell, so a variable
    # set here would be silently discarded and the check would be dead code that
    # always passes. (The same trap already cost this repo a smoke that printed
    # FAIL and exited 0.) The caller parses these tokens.
    if [ -f "$target/package-lock.json" ]; then
      if ! (cd "$target" && timeout "$STAGE_TIMEOUT" nice -n 10 \
              npm ci --no-audit --no-fund >/dev/null 2>&1); then
        # A sibling whose own committed lockfile will not install is drift of the
        # same family, and it must not be reported as the consumer's build bug.
        echo "!install:$sibrepo"
      fi
    fi
  done
}

# Fail fast, before any smoke boots: two smokes on one port make the guard flaky,
# and a flaky guard is worse than no guard. See check_port_collisions.
if [ "$MODE" = "smoke" ] && ! check_port_collisions; then
  write_aborted_report "two or more smokes declare the same default port — no smoke ran"
  exit 1
fi

results=()   # name<TAB>status<TAB>stage<TAB>seconds<TAB>detail
total=0; ok=0; failed=0; unguarded=0
no_smoke=0   # smoke mode only: repos with a committed HEAD but no smoke to run

# nul mode only. `files_scanned` is the floor that stops this guard passing
# vacuously: a walk that reads nothing finds no NUL bytes and reports a clean
# fleet, and "0 files scanned" is precisely the shape of the failure being
# tested for. The status reader refuses a report whose floor is not met, so the
# number has to be carried rather than merely printed.
files_scanned=0
generated_with_nul=()   # "<repo>/<path>\t<nul count>" — named, never failed
# node mode only: packages that install and build but declare no `check` script,
# so nothing in this sweep executes an assertion about their behavior. Named in
# the report rather than counted as ok-and-done, for the same reason --smoke
# names the repos it has no smoke for: an uncovered package that goes unnamed is
# read as a covered one.
without_check=()
# --with-tests only: one line per repo saying which test files its `go test ./...`
# did NOT compile. `go test ./...` omits tag-gated files without saying so, and the
# fleet holds 16 such entry points; a green that does not state its scope is a claim
# about the files it built, stated as a claim about the repo. Card `2e96a48b`.
test_scopes=()
# The two exclusions that used to leave no trace at all, and the reason this
# accounting exists. Every OTHER way a directory leaves this sweep is already
# announced — a linked worktree is listed in `worktrees`, a directory with no
# committed HEAD is counted in `unguarded`, a repo with no smoke script is
# counted in `no_smoke` and named in `without_smoke`. These two were not.
#
# They are the two largest exclusions that nothing else announces — not the two
# largest outright, which they once were: linked worktrees now leave this sweep
# in greater numbers than either. No count is written here on purpose. Both sets
# are published in the report as without_go_mod and without_main_package, so a
# reader counts them from the run in front of them rather than from this line.
#
# That mattered because the shrinkage is invisible in the direction that looks
# healthy. A repo that loses its go.mod, or whose only `package main` moves
# somewhere the sweep cannot see, drops out of `repos_total` — and `ok: N/N`
# still prints, one repo smaller and just as green.
without_go_mod=()        # build + smoke + settings: a directory under the root with no go.mod
without_main_package=()  # smoke only: a Go repo whose HEAD ships no `package main`
# settings only: a Go repo whose committed non-test source never imports
# servicesettings. "<repo>\t<yes|no>", the second field saying whether HEAD
# ships a `package main` — a service still reading the environment on its own,
# as against a library with no environment of its own to declare.
without_servicesettings=()
# settings only: the floor. A sweep that runs no scan test fails none, so the
# number that actually ran and passed is carried for the status reader to gate on.
scan_tests_passed=0
# The scan tests --settings runs, by name. Every converted repo names its test
# this way (llm-bridge-server started it; the stores copied it), and the sweep
# counts the declarations at HEAD against the PASS lines, so a test renamed out
# of this pattern shows up as a repo that declares none rather than as a pass.
SETTINGS_SCAN_TEST_PATTERN='TestEveryEnvironmentVariable[A-Za-z0-9_]*IsDeclared'
SERVICESETTINGS_IMPORT='"github.com/kayushkin/llm-bridge/servicesettings"'
skipped_by_only=0        # any mode: excluded by --only, so the accounting still closes

if [ "$MODE" = "node" ]; then
  while IFS=$'\t' read -r repo sub; do
    [ -n "$repo" ] || continue
    pkg="$repo${sub:+/$sub}"
    [ -n "$ONLY" ] && [ "$pkg" != "$ONLY" ] && [ "$repo" != "$ONLY" ] && continue
    total=$((total + 1))

    # A package with no committed lockfile cannot be installed reproducibly at
    # all — `npm ci` refuses without one, and that refusal is the guard's whole
    # premise. Report it rather than skipping it: an unguarded package is
    # precisely where the next silent break will live. (Same call as the Go
    # pass makes for a repo with no committed HEAD.)
    pm=$(lockfile_at_head "$repo" "$sub")
    if [ "$pm" = "none" ]; then
      unguarded=$((unguarded + 1))
      results+=("$pkg	unguarded	-	0	HEAD ships no lockfile — npm ci cannot install it reproducibly")
      echo "UNGUARDED $pkg (no committed lockfile)"
      continue
    fi
    if ! command -v "$pm" >/dev/null 2>&1; then
      unguarded=$((unguarded + 1))
      results+=("$pkg	unguarded	-	0	HEAD declares $pm (via its lockfile) but $pm is not installed on this host")
      echo "UNGUARDED $pkg ($pm not installed)"
      continue
    fi

    ws="$WORK_ROOT/node-$repo"
    mkdir -p "$ws"
    repo_start=$(date +%s)

    how=$(provision "$repo" "$ws")
    if [ "$how" != "clone" ]; then
      results+=("$pkg	fail	clone	0	could not clone committed HEAD: $how")
      failed=$((failed + 1)); echo "FAIL      $pkg (clone: $how)"
      rm -rf "$ws"; continue
    fi

    dir="$ws/$repo${sub:+/$sub}"
    # The package under audit is installed below, by the stages; claimed here so
    # a sibling that links back to it does not install it a second time.
    claim_package_install "$dir" "$ws"
    dep_tokens=$(resolve_file_deps "$dir" "$ws")
    # A sibling that will not install from its own committed lockfile is drift of
    # the same family, and reporting it as the CONSUMER's build failure would send
    # whoever reads this to the wrong repo entirely.
    sibling_fail=$(echo "$dep_tokens" | sed -n 's/^!install://p' | tr '\n' ' ' | sed 's/ *$//')
    degraded=$(echo "$dep_tokens" | grep -v '^!' | tr '\n' ' ' | sed 's/ *$//')

    status="ok"; stage="-"; detail=""

    if [ -n "$sibling_fail" ]; then
      failed=$((failed + 1))
      secs=$(( $(date +%s) - repo_start ))
      results+=("$pkg	fail	sibling	$secs	the file: sibling $sibling_fail does not install from its own committed lockfile")
      echo "FAIL      $pkg — sibling: $sibling_fail does not install from its committed lockfile"
      rm -rf "$ws"; continue
    fi

    # install. `npm ci`, never `npm install` — see lockfile_at_head.
    case "$pm" in
      npm)  run_stage "$dir" npm ci --no-audit --no-fund ;;
      pnpm) run_stage "$dir" pnpm install --frozen-lockfile ;;
      yarn) run_stage "$dir" yarn install --frozen-lockfile ;;
    esac
    rc=$?
    if [ "$rc" -ne 0 ]; then
      status="fail"; stage="install"
      # npm puts the REASON at the top and pages of usage boilerplate underneath,
      # so this reads from the head, not the tail. Tailing it produced the useless
      # detail "aliases: clean-install, ic, install-clean" for a failure whose
      # actual message was "package.json and package-lock.json are not in sync" —
      # and that detail line is the entire thing a human sees at 03:30.
      # head -3, not more: npm prints `code EUSAGE`, then the one sentence that
      # actually explains it, then the first concrete fact (Missing: x from lock
      # file). Line four is already into the option help ("Sets the strategy for
      # installing packages..."), which is noise in an alert.
      detail=$(echo "$STAGE_OUT" \
        | sed 's/^npm error *//' \
        | grep -vE '^[[:space:]]*$|^Usage:|^Options:|^Run "npm help|^aliases:|^Clean install a project|^npm ci$|^A complete log|^\[|^--' \
        | head -3 | tr '\n' ' ' | cut -c1-500)
      [ "$rc" -eq 124 ] && detail="$pm install timed out after ${STAGE_TIMEOUT}s"
    fi

    # build — the package's OWN declared script, and only if it declares one.
    # A package with no build script (a types-only package, say) has nothing to
    # build; that is not a coverage gap, and inventing a build for it would be
    # asserting a contract the package never adopted.
    if [ "$status" = "ok" ] && node -e '
        const pkg = require(process.argv[1] + "/package.json");
        process.exit((pkg.scripts && pkg.scripts.build) ? 0 : 1);
      ' "$dir" 2>/dev/null; then
      run_stage "$dir" npm run build
      rc=$?
      if [ "$rc" -ne 0 ]; then
        status="fail"; stage="build"
        detail=$(echo "$STAGE_OUT" | grep -iE 'error|failed|not found|cannot|ENOENT' | head -4 | tr '\n' ' ' | cut -c1-500)
        [ -z "$detail" ] && detail=$(echo "$STAGE_OUT" | grep -vE '^\s*$' | tail -4 | tr '\n' ' ' | cut -c1-500)
        [ "$rc" -eq 124 ] && detail="build timed out after ${STAGE_TIMEOUT}s"
      fi
    fi

    # artifact — the stage with no Go equivalent, and the reason this mode exists.
    #
    # bridge-ui, dash and kayushkin.com all COMMIT their build output, and
    # what gets served IS that committed directory. So a bundle that no longer
    # matches the source it claims to be built from is not a cosmetic diff — it
    # is stale JavaScript shipped to real users, from a tree whose `git status`
    # is clean and whose build is green.
    #
    # Having just built the committed source in a pristine clone, the clone must
    # still be pristine. Anything else means the committed artifact is not what
    # the committed source produces. Only fires where the output is tracked:
    # where dist/ is gitignored (miditab, the frontends) git says nothing, so the
    # check registers itself by the same convention the smokes do.
    if [ "$status" = "ok" ]; then
      dirty=$(git -C "$dir" status --porcelain 2>/dev/null | head -6 | tr '\n' ' ' | sed 's/  */ /g' | cut -c1-400)
      if [ -n "$dirty" ]; then
        status="fail"; stage="artifact"
        detail="committed build output is STALE — building the committed source changed the tree: $dirty"
      fi
    fi

    # check — the package's OWN declared `check` script, and only if it declares
    # one. See the header: this is the build stage's contract applied to the
    # second script a package can adopt, not a new one imposed on it.
    #
    # Ordered AFTER artifact deliberately. The artifact stage's claim is exactly
    # "building the committed source changed the tree", and a check script is
    # free to write scratch files (bridge-ui's bundles itself into
    # node_modules/.cache). Run it first and any such write is misattributed to
    # the build, turning a stage whose whole value is precision into a stage that
    # cries stale-bundle at a test artifact.
    if [ "$status" = "ok" ]; then
      if node -e '
          const pkg = require(process.argv[1] + "/package.json");
          process.exit((pkg.scripts && pkg.scripts.check) ? 0 : 1);
        ' "$dir" 2>/dev/null; then
        run_stage "$dir" npm run check
        rc=$?
        if [ "$rc" -ne 0 ]; then
          status="fail"; stage="check"
          # A render check reports its own failures in prose ("FAIL: ..."), and
          # that line is the entire thing a human sees at 03:30 — so it is read
          # ahead of npm's exit-code boilerplate, never from the tail.
          detail=$(echo "$STAGE_OUT" \
            | grep -E '^(FAIL|✗|not ok)|assert|Error|error:' | head -4 | tr '\n' ' ' | cut -c1-500)
          [ -z "$detail" ] && detail=$(echo "$STAGE_OUT" | grep -vE '^\s*$' | tail -4 | tr '\n' ' ' | cut -c1-500)
          [ "$rc" -eq 124 ] && detail="check timed out after ${STAGE_TIMEOUT}s"
        fi
      else
        without_check+=("$pkg")
      fi
    fi

    secs=$(( $(date +%s) - repo_start ))
    if [ "$status" = "ok" ]; then
      ok=$((ok + 1))
      [ -n "$degraded" ] && detail="verified against working-tree copies of: $degraded"
      echo "OK        $pkg (${secs}s)${degraded:+  [degraded: $degraded]}"
    else
      failed=$((failed + 1))
      echo "FAIL      $pkg — $stage: $detail"
    fi
    results+=("$pkg	$status	$stage	$secs	$detail")
    rm -rf "$ws"
  done < <(list_node_packages)
fi

# The ELF hygiene sweep. Walks every git repo under ~/repos and flags any that
# committed an ELF binary at HEAD. Reads blobs straight out of git — no clone, no
# toolchain — so it is cheap enough to scan the whole fleet in one pass. Fills in
# results/counters like the node block, then the Go sweep is skipped below.
if [ "$MODE" = "elf" ]; then
  for path in "$REPOS_DIR"/*/; do
    name=$(basename "$path")
    if [ -n "$ONLY" ] && [ "$name" != "$ONLY" ]; then
      skipped_by_only=$((skipped_by_only + 1)); continue
    fi
    is_linked_worktree "$path" && continue
    total=$((total + 1))

    if ! git -C "$path" rev-parse --git-dir >/dev/null 2>&1; then
      # No committed HEAD, so there is nothing to scan. Report it rather than
      # passing it silently — the same call the Go and node passes make.
      unguarded=$((unguarded + 1))
      results+=("$name	unguarded	-	0	not a git repo — no committed HEAD to scan for binaries")
      echo "UNGUARDED $name (not a git repo)"
      continue
    fi

    repo_start=$(date +%s)
    # Each hit is "<path>\t<bytes>". One `git cat-file --batch` per repo, fed the
    # hash of every blob at HEAD, reading only enough of each to test the magic.
    hits=$(REPO="$path" python3 -c '
import os, subprocess, sys
ELF = b"\x7fELF"
repo = os.environ["REPO"]
ls = subprocess.run(["git", "-C", repo, "ls-tree", "-r", "HEAD"],
                    capture_output=True)
if ls.returncode != 0:
    sys.exit(0)
entries = []  # (blob_hash, path)
for line in ls.stdout.decode("utf-8", "surrogateescape").splitlines():
    meta, _, fpath = line.partition("\t")
    parts = meta.split()
    if len(parts) < 3 or parts[1] != "blob":
        continue
    entries.append((parts[2], fpath))
if not entries:
    sys.exit(0)
proc = subprocess.Popen(["git", "-C", repo, "cat-file", "--batch"],
                        stdin=subprocess.PIPE, stdout=subprocess.PIPE)
req = b"".join((h + "\n").encode() for h, _ in entries)
out = proc.communicate(req)[0]
i = 0
for _, fpath in entries:
    nl = out.index(b"\n", i)
    header = out[i:nl].split()
    i = nl + 1
    # A blob header is "<hash> blob <size>"; anything else (a missing object)
    # has no content section to skip. HEAD hashes always resolve, but be safe.
    if len(header) < 3:
        continue
    size = int(header[2])
    content = out[i:i + size]
    i += size + 1  # trailing newline after the content
    if content[:4] == ELF:
        print("%s\t%d" % (fpath, size))
')
    secs=$(( $(date +%s) - repo_start ))

    if [ -z "$hits" ]; then
      ok=$((ok + 1))
      results+=("$name	ok	-	$secs	")
      echo "OK        $name (${secs}s)"
    else
      failed=$((failed + 1))
      # Format each hit as "path (X.XMB)" and join with "; " for the report line.
      detail=$(echo "$hits" | python3 -c '
import sys
parts = []
for line in sys.stdin.read().splitlines():
    if not line.strip():
        continue
    fpath, _, size = line.partition("\t")
    mb = int(size) / 1e6 if size.isdigit() else 0
    parts.append("%s (%.1fMB)" % (fpath, mb))
print("; ".join(parts))
')
      results+=("$name	fail	elf	$secs	committed ELF binaries: $detail")
      echo "FAIL      $name — committed ELF binaries: $detail"
    fi
  done
fi

if [ "$MODE" = "nul" ]; then
  for path in "$REPOS_DIR"/*/; do
    name=$(basename "$path")
    if [ -n "$ONLY" ] && [ "$name" != "$ONLY" ]; then
      skipped_by_only=$((skipped_by_only + 1)); continue
    fi
    is_linked_worktree "$path" && continue
    total=$((total + 1))

    if ! git -C "$path" rev-parse --git-dir >/dev/null 2>&1; then
      # No committed HEAD, so there is nothing to scan. Reported rather than
      # passed silently — the same call every other mode makes.
      unguarded=$((unguarded + 1))
      results+=("$name	unguarded	-	0	not a git repo — no committed HEAD to scan for NUL bytes")
      echo "UNGUARDED $name (not a git repo)"
      continue
    fi

    repo_start=$(date +%s)
    # Output is one line per scanned repo of counts, then one line per hit:
    #   "#	<scanned>	<generated_hits>"
    #   "<path>	<nul count>	<source|generated>"
    #
    # ⚠️ Written in python reading raw bytes, NEVER with the harness `grep`.
    # That wrapper runs with -I and skips binary files, so it is precisely the
    # tool that cannot see this defect: pointing it at an offending file returns
    # zero matches and exit 1, which is indistinguishable from a clean file.
    #
    # Reads committed blobs at HEAD, not the working tree, for the same reason
    # --elf does: a NUL saved only on somebody's disk is not what a clone
    # carries, and one already fixed in the tree but stale on disk must not read
    # as still committed. It also means test trees, scripts and every other
    # committed directory are in scope for free — which matters, because the
    # first draft of the in-repo scan that found this walked `src/` alone, and
    # writing the very next line of that draft copied a raw NUL into the
    # scanning file itself. It sat green while the file making the assertion was
    # binary and unsearchable. A guard that cannot see the tree it lives in is
    # one that an editing slip switches off.
    scan=$(REPO="$path" python3 -c '
import os, subprocess, sys

# Source extensions only. A NUL in a .png or a .ttf is not a defect, and a
# committed compiled binary is --elf s job, not this one. Derived from what the
# fleet actually commits rather than guessed: a survey of every blob at HEAD
# across ~/repos on 2026-08-15 found .go .ts .tsx .md .sh .css .js .json .html
# .py .sql .kt .svg .yaml .cjs .mjs .conf .xml .yml .txt .toml .kts .rs and
# .service carrying real source, and the binary extensions below them (.png
# .map .gz .ttf .ico .db) carrying none.
SOURCE_EXTENSIONS = {
    ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".sh", ".bash",
    ".kt", ".kts", ".rs", ".java", ".rb", ".php", ".c", ".h", ".cpp", ".hpp",
    ".sql", ".css", ".scss", ".less", ".html", ".htm", ".md", ".json", ".jsonl",
    ".yaml", ".yml", ".toml", ".xml", ".svg", ".txt", ".conf", ".service",
    ".properties", ".gradle", ".proto", ".tf", ".ini", ".cfg", ".env",
}

# Generated trees. A bundle here can carry a NUL, but only ever because a
# source file upstream of it does, so failing on it would report the same
# defect twice and stay red until somebody re-ran a build. Counted and named
# separately instead — named is the part that matters, because the count is of
# hashed build artifacts and changes with every deploy that commits a rebuild.
# Every hit seen so far is a bundle of a source file this mode fails on in its
# own right, which is why naming them and failing only on the source is enough.
GENERATED_DIRECTORIES = {"node_modules", "dist", "vendor"}

repo = os.environ["REPO"]
ls = subprocess.run(["git", "-C", repo, "ls-tree", "-r", "HEAD"],
                    capture_output=True)
if ls.returncode != 0:
    sys.exit(0)
entries = []  # (blob_hash, path, is_generated)
for line in ls.stdout.decode("utf-8", "surrogateescape").splitlines():
    meta, _, fpath = line.partition("\t")
    parts = meta.split()
    if len(parts) < 3 or parts[1] != "blob":
        continue
    if os.path.splitext(fpath)[1].lower() not in SOURCE_EXTENSIONS:
        continue
    generated = any(part in GENERATED_DIRECTORIES for part in fpath.split("/")[:-1])
    entries.append((parts[2], fpath, generated))

hits = []
if entries:
    proc = subprocess.Popen(["git", "-C", repo, "cat-file", "--batch"],
                            stdin=subprocess.PIPE, stdout=subprocess.PIPE)
    req = b"".join((h + "\n").encode() for h, _, _ in entries)
    out = proc.communicate(req)[0]
    i = 0
    for _, fpath, generated in entries:
        nl = out.index(b"\n", i)
        header = out[i:nl].split()
        i = nl + 1
        # A blob header is "<hash> blob <size>"; anything else (a missing
        # object) has no content section to skip. HEAD hashes always resolve,
        # but be safe.
        if len(header) < 3:
            continue
        size = int(header[2])
        content = out[i:i + size]
        i += size + 1  # trailing newline after the content
        count = content.count(b"\x00")
        if count:
            hits.append((fpath, count, "generated" if generated else "source"))

generated_hits = sum(1 for _, _, kind in hits if kind == "generated")
print("#\t%d\t%d" % (len(entries), generated_hits))
for fpath, count, kind in hits:
    print("%s\t%d\t%s" % (fpath, count, kind))
')
    secs=$(( $(date +%s) - repo_start ))

    scanned_here=$(printf '%s\n' "$scan" | awk -F'\t' '$1=="#"{print $2; exit}')
    : "${scanned_here:=0}"
    files_scanned=$((files_scanned + scanned_here))

    # Every generated-tree hit, carried to the report so it is named rather than
    # swallowed. It is not a failure — see GENERATED_DIRECTORIES above.
    while IFS=$'\t' read -r fpath count kind; do
      [ "$kind" = "generated" ] || continue
      generated_with_nul+=("$name/$fpath	$count")
    done < <(printf '%s\n' "$scan")

    detail=$(printf '%s\n' "$scan" | python3 -c '
import sys
parts = []
for line in sys.stdin.read().splitlines():
    fields = line.split("\t")
    if len(fields) != 3 or fields[0] == "#" or fields[2] != "source":
        continue
    parts.append("%s (%s NUL)" % (fields[0], fields[1]))
print("; ".join(parts))
')

    if [ -z "$detail" ]; then
      ok=$((ok + 1))
      results+=("$name	ok	-	$secs	")
      echo "OK        $name ($scanned_here source files, ${secs}s)"
    else
      failed=$((failed + 1))
      results+=("$name	fail	nul	$secs	raw NUL in committed source: $detail")
      echo "FAIL      $name — raw NUL in committed source: $detail"
    fi
  done
fi

# The Go sweep. Skipped wholesale in --node, --elf and --nul modes, which walk
# their own targets instead of go.mod and have already filled in
# results/counters above.
repo_dirs=()
[ "$MODE" != "node" ] && [ "$MODE" != "elf" ] && [ "$MODE" != "nul" ] && repo_dirs=("$REPOS_DIR"/*/)

for path in ${repo_dirs+"${repo_dirs[@]}"}; do
  name=$(basename "$path")
  # Order matters, and it is the accounting that fixes it. A linked worktree is
  # tested FIRST, because it is not a directory this sweep has an opinion about
  # at all — it is already named in `worktrees`, and letting it reach the go.mod
  # test would list a worktree of a non-Go repo in BOTH lists and break the
  # identity the reader checks.
  is_linked_worktree "$path" && continue
  if [ -n "$ONLY" ] && [ "$name" != "$ONLY" ]; then
    skipped_by_only=$((skipped_by_only + 1)); continue
  fi
  if [ ! -f "$path/go.mod" ]; then
    # Not a Go repository, so this sweep has nothing to build. Out of scope, not
    # a coverage gap — but named, because "out of scope" and "silently stopped
    # being covered" look identical from the report otherwise.
    without_go_mod+=("$name"); continue
  fi

  if ! git -C "$path" rev-parse --git-dir >/dev/null 2>&1; then
    # No committed HEAD exists, so there is nothing for this guard to verify.
    # Report it rather than passing it silently: an unguarded repo is precisely
    # where the next 3.5-month break will live.
    total=$((total + 1))
    results+=("$name	unguarded	-	0	not a git repo — no committed HEAD to build")
    unguarded=$((unguarded + 1))
    echo "UNGUARDED $name (not a git repo)"
    continue
  fi

  if [ "$MODE" = "smoke" ]; then
    # A repo with no main package produces no binary, so there is nothing to
    # boot and it is out of scope — not a coverage gap. Asked of HEAD, not the
    # working tree, and answered without the go toolchain so that the coverage
    # count costs nothing.
    #
    # Named, not dropped. This is the largest exclusion the smoke mode itself
    # makes — linked worktrees leave earlier and in greater numbers, so it is not
    # the largest in the sweep — and its size is published as without_main_package
    # rather than asserted here. Until 2026-08-08 the only record that it had
    # happened at all was the gap between --build's repos_total and --smoke's,
    # which nothing compares. A repo whose `package main` moves into
    # a directory that is not committed leaves the smoke gate here, and the gate
    # reports one fewer repo passing out of one fewer repo total.
    if ! git -C "$path" grep -qE '^package main$' HEAD -- '*.go' 2>/dev/null; then
      without_main_package+=("$name"); continue
    fi
    total=$((total + 1))

    case "$(smoke_status "$path")" in
      none)
        no_smoke=$((no_smoke + 1))
        results+=("$name	no-smoke	-	0	HEAD ships no scripts/e2e-smoke.sh — this binary is never booted by the guard")
        echo "NO-SMOKE  $name"
        continue ;;
      not-exec)
        failed=$((failed + 1))
        results+=("$name	fail	mode	0	scripts/e2e-smoke.sh is committed non-executable (mode is not 100755), so it would silently never run")
        echo "FAIL      $name — scripts/e2e-smoke.sh committed non-executable"
        continue ;;
    esac
  elif [ "$MODE" = "settings" ]; then
    # Asked of HEAD's non-test source, without the toolchain, like --smoke's
    # main-package test. A test file importing the library for MapEnvironment
    # does not make a repo a converted service.
    if ! git -C "$path" grep -qF "$SERVICESETTINGS_IMPORT" HEAD -- '*.go' ':(exclude)*_test.go' 2>/dev/null; then
      ships_main=no
      git -C "$path" grep -qE '^package main$' HEAD -- '*.go' 2>/dev/null && ships_main=yes
      without_servicesettings+=("$name	$ships_main"); continue
    fi
    total=$((total + 1))
    scan_tests_declared=$(git -C "$path" grep -hoE "^func ${SETTINGS_SCAN_TEST_PATTERN}\\(" HEAD -- '*_test.go' 2>/dev/null | wc -l)
    if [ "$scan_tests_declared" -eq 0 ]; then
      failed=$((failed + 1))
      detail="imports servicesettings but HEAD declares no ${SETTINGS_SCAN_TEST_PATTERN} test, so nothing holds its environment reads to the declarations"
      results+=("$name	fail	no-scan-test	0	$detail")
      echo "FAIL      $name — $detail"
      continue
    fi
  else
    total=$((total + 1))
  fi

  ws="$WORK_ROOT/$name"
  mkdir -p "$ws"
  repo_start=$(date +%s)

  how=$(provision "$name" "$ws")
  if [ "$how" != "clone" ]; then
    results+=("$name	fail	clone	0	could not clone committed HEAD: $how")
    failed=$((failed + 1)); echo "FAIL      $name (clone: $how)"
    rm -rf "$ws"; continue
  fi

  degraded=$(resolve_replaces "$ws/$name" "$ws" | tr '\n' ' ' | sed 's/ *$//')

  status="ok"; stage="-"; detail=""

  if [ "$MODE" = "settings" ]; then
    # -count=1 because a cached PASS is a result from some earlier tree. -v
    # because the exit code cannot tell "the scan passed" from "no test matched",
    # and the PASS lines can.
    run_stage "$ws/$name" go test -count=1 -v -run "^${SETTINGS_SCAN_TEST_PATTERN}\$" ./...
    rc=$?
    passed=$(grep -cE "^--- PASS: ${SETTINGS_SCAN_TEST_PATTERN} " <<<"$STAGE_OUT")
    if [ "$rc" -ne 0 ]; then
      status="fail"; stage="test"
      detail=$(grep -E '^\s*--- FAIL|_test\.go:[0-9]+:|^# |cannot|undefined' <<<"$STAGE_OUT" | head -8 | tr '\n' ' ' | cut -c1-500)
      [ -n "$detail" ] || detail=$(grep -v '^$' <<<"$STAGE_OUT" | tail -6 | tr '\n' ' ' | cut -c1-500)
      [ "$rc" -eq 124 ] && detail="timed out after ${STAGE_TIMEOUT}s"
    elif [ "$passed" -lt "$scan_tests_declared" ]; then
      status="fail"; stage="count"
      detail="HEAD declares $scan_tests_declared scan test(s) and $passed ran and passed — a scan behind a build tag, skipped, or in a package ./... does not reach is a scan that did not run"
    fi
    scan_tests_passed=$((scan_tests_passed + passed))
    secs=$(( $(date +%s) - repo_start ))
    if [ "$status" = "ok" ]; then
      ok=$((ok + 1))
      detail="$passed scan test(s) passed${degraded:+; verified against working-tree copies of: $degraded}"
      echo "OK        $name (${secs}s, $passed scan test(s))${degraded:+  [degraded: $degraded]}"
    else
      failed=$((failed + 1))
      echo "FAIL      $name — $stage: $detail"
    fi
    results+=("$name	$status	$stage	$secs	$detail")
    rm -rf "$ws"
    continue
  fi

  if [ "$MODE" = "smoke" ]; then
    # The workspace deliberately mirrors ~/repos: the repo sits at $ws/$name and
    # its replace-siblings sit beside it at $ws/<sibling>. A smoke that reaches
    # for a sibling the way llm-bridge-server's does — $(dirname $REPO_DIR)/log-store
    # — therefore resolves to the sibling's CLEAN CLONE, not to a working tree.
    run_smoke "$ws/$name" "$ws"
    rc=$?
    if [ "$rc" -ne 0 ]; then
      status="fail"; stage="smoke"
      detail=$(echo "$STAGE_OUT" | grep -vE '^\s*$' | tail -8 | tr '\n' ' ' | cut -c1-500)
      [ "$rc" -eq 124 ] && detail="smoke timed out after ${SMOKE_TIMEOUT}s"
    fi

    secs=$(( $(date +%s) - repo_start ))
    if [ "$status" = "ok" ]; then
      ok=$((ok + 1))
      # A hermetic smoke writes nothing under HOME. One that does still passes —
      # it is not a broken binary — but it is one missing override away from
      # having written to the LIVE database instead, so say so out loud.
      #
      # The go toolchain's own footprint is excluded: it plants .config/go and
      # .cache under whatever HOME it is handed, no matter what the smoke does.
      # Reporting that would mark every repo non-hermetic, and a warning that
      # fires on everything says nothing.
      strays=$(find "$ws/home" -mindepth 1 -maxdepth 3 \
        -not -path "$ws/home/.cache*" \
        -not -path "$ws/home/.config" \
        -not -path "$ws/home/.config/go*" \
        2>/dev/null | head -3 | tr '\n' ' ')
      [ -n "$strays" ] && detail="not hermetic — wrote under HOME: $strays"
      echo "OK        $name (${secs}s)${detail:+  [$detail]}"
    else
      failed=$((failed + 1))
      echo "FAIL      $name — smoke: $detail"
    fi
    results+=("$name	$status	$stage	$secs	$detail")
    rm -rf "$ws"
    continue
  fi

  # The two `go build` invocations have opposite failure modes, so choose per repo:
  #
  #   go build ./...          drops each main package's binary into the CURRENT
  #                           directory, named after the package. dash keeps its
  #                           main package in server/, so the write
  #                           collides with that very directory — `build output
  #                           "server" already exists and is a directory`.
  #   go build -o DIR/ ./...  sends binaries elsewhere, but REFUSES a tree with no
  #                           main package at all — `no main packages to build` —
  #                           which is most of the store/bridge libraries here.
  #
  # Neither is a defect in the tree; both repos compile and vet clean. A guard that
  # reports either as a break is crying wolf, and its own verdict stops being read.
  outdir="$ws/.build-out"
  mkdir -p "$outdir"

  # Build this repo the way the repo says it must be built. An empty result is
  # the normal case and means a bare `go build` is right for it.
  repo_go_tags "$ws/$name"
  repo_tags="$REPO_GO_TAGS"
  tagflag=()
  [ -n "$repo_tags" ] && tagflag=(-tags "$repo_tags")
  if [ -n "$GO_TAGS_UNREADABLE" ]; then
    # Refuse rather than guess. A tag we half-read builds something other than
    # what the repo asked for, and still reports green.
    status="fail"; stage="tags"
    detail="Makefile declares GO_TAGS=$GO_TAGS_UNREADABLE, which this guard cannot read literally"
    secs=$(( $(date +%s) - repo_start ))
    failed=$((failed + 1))
    echo "FAIL      $name — tags: $detail"
    results+=("$name	fail	tags	$secs	$detail")
    rm -rf "$ws"
    continue
  fi

  stages=(build vet)
  [ "$WITH_TESTS" -eq 1 ] && stages+=(test)
  for s in "${stages[@]}"; do
    if [ "$s" = "build" ]; then
      # If go list can't resolve the tree, it prints nothing and we fall through to
      # plain `go build`, which surfaces the real dependency error rather than hiding
      # it behind "no main packages".
      if (cd "$ws/$name" && go list -f '{{.Name}}' ./... 2>/dev/null | grep -qx main); then
        run_stage "$ws/$name" go build "${tagflag[@]}" -o "$outdir/" ./...
      else
        run_stage "$ws/$name" go build "${tagflag[@]}" ./...
      fi
    else
      run_stage "$ws/$name" go "$s" "${tagflag[@]}" ./...
    fi
    # Capture rc directly. Reading $? inside `if ! run_stage ...; then` yields the
    # status of the negation (always 0), so the timeout branch below could never fire.
    rc=$?
    if [ "$rc" -ne 0 ]; then
      status="fail"; stage="$s"
      # Read the failure AHEAD of the boilerplate, never from the head of the
      # stream. `go test ./...` prints one line per package, so a repo with many
      # packages emits dozens of `?  pkg [no test files]` and `ok  pkg` lines
      # BEFORE the first `--- FAIL:` block, and `head -6` took those.
      #
      # This is HALF the defect. The other half is in the report writer below
      # (`"detail": "\t".join(rest)`), which used to keep only the detail's own
      # first tab-separated field -- and go test output is tab-separated, so what
      # actually reached the report was the four characters `?   `. Measured as a
      # 2x2 over a fixture repo with eight silent packages and a failing test in
      # a ninth: each fix is independently necessary and NEITHER IS SUFFICIENT.
      # Repair one and the stored detail is still useless, in a different way.
      #
      # Measured over three stored fleet sweeps (2026-08-22, and both runs of
      # 2026-08-31): 4 of 13 stage=test failures stored a detail naming no test.
      # Deterministic, not flaky -- `logstack` has failed to name its test in
      # every sweep since 2026-08-22 and `scheduler` does the same. Those are
      # exactly the two repos with enough packages to push the FAIL past the cut.
      #
      # The selection rule here is the one the npm `check` stage above already
      # states for itself -- "read ahead of npm's exit-code boilerplate, never
      # from the tail". The Go stage never got it: one authoring, one copy short.
      #
      # The `grep -v '^#'` is kept: it drops go build's `# package/path` headers
      # while the `.go:NN:` line under each one carries the actual error.
      # Falls back to the old behavior when nothing matches, so a stage that
      # fails in a shape nobody anticipated still reports something, not nothing.
      detail=$(echo "$STAGE_OUT" | grep -v '^#' \
        | grep -E '\.go:[0-9]+:|^--- FAIL:|^FAIL[[:space:]]|^panic:' \
        | head -6 | tr '\n' ' ' | cut -c1-500)
      [ -z "$detail" ] && detail=$(echo "$STAGE_OUT" | grep -v '^#' | grep -v '^$' | head -6 | tr '\n' ' ' | cut -c1-500)
      [ "$rc" -eq 124 ] && detail="timed out after ${STAGE_TIMEOUT}s"
      break
    fi
  done

  # State what `go test ./...` did not compile, on the same clean clone the stages
  # ran in and before it is reclaimed. Only under --with-tests: without that flag no
  # test was executed here at all, so there is no green whose scope needs stating.
  #
  # The module lives in ~/.nightly-shared, which is NOT part of this repository, so
  # a checkout on another box will not have it. When it is missing the report says
  # so per repo rather than omitting the field: an absent scope and a clean scope
  # read identically once they are both "no line", and only one of them is a fact.
  if [ "$WITH_TESTS" -eq 1 ]; then
    if [ -r "$SCOPE_MODULE" ]; then
      scope_line=$(python3 "$SCOPE_MODULE" --scope "$ws/$name" go test ./... 2>&1) \
        || scope_line="UNSTATED: $SCOPE_MODULE exited non-zero: $(echo "$scope_line" | tr '\n' ' ' | cut -c1-200)"
    else
      scope_line="UNSTATED: no scope module at $SCOPE_MODULE"
    fi
    test_scopes+=("$name	$scope_line")
  fi

  secs=$(( $(date +%s) - repo_start ))
  if [ "$status" = "ok" ]; then
    ok=$((ok + 1))
    [ -n "$degraded" ] && detail="verified against working-tree copies of: $degraded"
    # State the scope with the green. A pass built with tags is a different
    # measurement from a bare one, and a reader cannot tell them apart after
    # the fact unless the row says which was run.
    [ -n "$repo_tags" ] && detail="${detail:+$detail; }built with -tags $repo_tags"
    echo "OK        $name (${secs}s)${degraded:+  [degraded: $degraded]}${repo_tags:+  [-tags $repo_tags]}"
  else
    failed=$((failed + 1))
    echo "FAIL      $name — go $stage: $detail"
  fi
  results+=("$name	$status	$stage	$secs	$detail")
  rm -rf "$ws"   # reclaim as we go; the box runs tight on disk-backed tmp
done

finished_epoch=$(date +%s)

printf '%s\n' "${results[@]}" |
  STARTED_AT="$started_at" \
  DURATION=$((finished_epoch - start_epoch)) \
  GO_VERSION="$(command -v go >/dev/null 2>&1 && go env GOVERSION || echo '')" \
  NODE_VERSION="$(command -v node >/dev/null 2>&1 && node --version || echo '')" \
  WITH_TESTS="$WITH_TESTS" \
  TEST_SCOPES="$(printf '%s\n' ${test_scopes+"${test_scopes[@]}"})" \
  MODE="$MODE" \
  ONLY="$ONLY" \
  TOTAL="$total" OK="$ok" FAILED="$failed" UNGUARDED="$unguarded" NO_SMOKE="$no_smoke" \
  WITHOUT_CHECK="$(printf '%s\n' ${without_check+"${without_check[@]}"})" \
  WORKTREES="$(printf '%s\n' ${linked_worktrees+"${linked_worktrees[@]}"})" \
  DIRECTORIES_SCANNED="$directories_scanned" \
  SKIPPED_BY_ONLY="$skipped_by_only" \
  WITHOUT_GO_MOD="$(printf '%s\n' ${without_go_mod+"${without_go_mod[@]}"})" \
  WITHOUT_MAIN_PACKAGE="$(printf '%s\n' ${without_main_package+"${without_main_package[@]}"})" \
  WITHOUT_SERVICESETTINGS="$(printf '%s\n' ${without_servicesettings+"${without_servicesettings[@]}"})" \
  SCAN_TESTS_PASSED="$scan_tests_passed" \
  FILES_SCANNED="$files_scanned" \
  GENERATED_WITH_NUL="$(printf '%s\n' ${generated_with_nul+"${generated_with_nul[@]}"})" \
  RESOLVED_REFS="$(cat "$RESOLVED_REFS_FILE" 2>/dev/null)" \
  REPORT="$REPORT" \
  python3 -c '
import json, os, sys
rows = []
for line in sys.stdin.read().splitlines():
    if not line.strip():
        continue
    name, status, stage, secs, *rest = line.split("\t")
    # The detail is EVERYTHING after the fourth field, not the first field of it.
    # `rest[0]` silently cut every detail at its first embedded tab -- and
    # `go test ./...` output is tab-separated ("?\tpkg\t[no test files]"), so a
    # red repo stored the four characters "?   " and nothing else. Measured: that
    # is exactly what `logstack` stored in every fleet sweep since 2026-08-22,
    # and `scheduler` in the sweeps of 2026-08-31.
    #
    # This is independent of which lines the detail is built from a few hundred
    # lines above, and fixing only that one leaves this one live: a compiler
    # error or a panic message carrying a tab would still be cut here.
    rows.append({
        "repo": name, "status": status, "stage": stage,
        "seconds": int(secs), "detail": "\t".join(rest),
    })
mode = os.environ["MODE"]
report = {
    "mode": mode,
    # The --only filter this sweep ran under, or "" for a full fleet sweep. A
    # filtered run writes the SAME report path as a full one, so without this the
    # two are indistinguishable: `--only healthcheck` leaves repos_total=1, ok=1
    # behind, and every status reader calls that a green fleet. The readers refuse
    # a report with a non-empty `only`, which is the repo rule that a guard which
    # quietly stopped covering something must not look like one that is passing.
    "only": os.environ["ONLY"],
    "generated_at": os.environ["STARTED_AT"],
    "duration_seconds": int(os.environ["DURATION"]),
    "go_version": os.environ["GO_VERSION"],
    "repos_total": int(os.environ["TOTAL"]),
    "ok": int(os.environ["OK"]),
    "failed": int(os.environ["FAILED"]),
    "failures": [r for r in rows if r["status"] == "fail"],
    "results": rows,
    # Directories under the repos root that are a second checkout of a repository
    # already in this sweep. Named rather than dropped: the counts above exclude
    # them, and a reader comparing repos_total against a directory listing needs
    # to see why the two differ. See is_linked_worktree.
    "worktrees": [
        {"dir": d, "repository": p}
        for d, _, p in (
            line.partition("\t") for line in os.environ["WORKTREES"].splitlines() if line.strip()
        )
    ],
}
# WHICH SOURCE was compiled. `git clone --local` checks out the source
# repository s currently checked-out branch, so a repo or a replace-sibling
# parked on a feature branch is what this sweep built -- and until this list
# existed, nothing in the report said so. A green read as "builds from its
# committed source" while meaning "built against whatever was checked out when
# cron fired".
#
# One row per repository this sweep MATERIALISED, which is a larger set than
# `results`: it includes every relative-replace sibling, and a sibling is cloned
# and installed but never built, so it appears nowhere else in this report.
#
# Recorded, not judged. Nothing here changes a status, and `off_default` is a
# count and not a failure -- an in-flight branch is the normal working state of
# this box, and reddening on it is a different guard with a different meaning.
# (No apostrophes in this block: it is embedded in a single-quoted shell string,
# and a nested quote silently ends it.)
#
# One repository can be provisioned SEVERAL times in a sweep: each repo gets its
# own workspace, so a shared replace-sibling is cloned once per consumer, and a
# repo that is also somebody s sibling is cloned as itself as well. Identical
# rows are therefore expected and are collapsed -- the same source at the same
# commit is one fact, not six.
#
# Rows for one repo that DISAGREE are kept, all of them, and that is deliberate.
# It can only happen if the source repository moved between two clones in the
# same sweep -- somebody switched branches while the guard was running -- which
# means different parts of one report were built against different source, and
# is the sharpest possible form of the very problem this list exists to expose.
# Collapsing on the name alone would hide it and pick a winner at random.
seen = set()
resolved_refs = []
for line in os.environ.get("RESOLVED_REFS", "").splitlines():
    if not line.strip():
        continue
    name, branch, commit, default_branch, default_commit, on_default = line.split("\t")
    row = (name, branch, commit, default_branch, default_commit, on_default)
    if row in seen:
        continue
    seen.add(row)
    resolved_refs.append({
        "repo": name,
        "branch": branch,
        "commit": commit,
        "default_branch": default_branch,
        "default_commit": default_commit,
        # yes / no / unknown / no-commit. `unknown` means no trunk was found to
        # compare against, `no-commit` means the source is not a git repository
        # and was copied from its working tree. Neither is a divergence.
        "on_default": on_default,
    })
resolved_refs.sort(key=lambda r: (r["repo"], r["commit"]))
report["resolved_refs"] = resolved_refs
report["resolved_off_default"] = sum(1 for r in resolved_refs if r["on_default"] == "no")
# Named separately from the count so a reader can tell a sweep that measured
# divergence from one that could not measure it. A run where this is large is a
# run whose off_default count means less than it looks.
report["resolved_ref_unknown"] = [
    r["repo"] for r in resolved_refs if r["on_default"] in ("unknown", "no-commit")
]
if mode != "node":
    # Coverage accounting. `repos_total` is what survived the filters; this says
    # what the filters removed, so the two can be reconciled instead of trusted.
    #
    # The identity every reader checks:
    #
    #   directories_scanned == repos_total
    #                        + len(worktrees)
    #                        + len(without_go_mod)          (build, smoke)
    #                        + len(without_main_package)    (smoke)
    #                        + skipped_by_only
    #
    # It is an identity, not a policy — no judgment about whether an exclusion
    # is acceptable, only that every directory left by a route somebody wrote
    # down. If it does not close, a directory vanished through a path that is
    # not in this list, which is the exact defect this whole family exists to
    # refuse: coverage that quietly shrank while the verdict stayed green.
    #
    # --node is excluded because its unit is a PACKAGE emitted by `git ls-tree`,
    # not a directory under the root, so there is no directory count to close
    # against. Its own coverage gap is tracked separately.
    report["directories_scanned"] = int(os.environ["DIRECTORIES_SCANNED"])
    report["skipped_by_only"] = int(os.environ["SKIPPED_BY_ONLY"])
if mode in ("build", "smoke", "settings"):
    # Directories under the repos root that are not Go repositories at all.
    report["without_go_mod"] = [
        d for d in os.environ["WITHOUT_GO_MOD"].splitlines() if d.strip()
    ]
if mode == "smoke":
    # repos_total counts only repos that BUILD A BINARY — a library has nothing
    # to boot, so counting it would make coverage look worse than it is.
    #
    # Which is true, and is exactly why the ones left out have to be named: the
    # sentence above is a claim about WHICH repos were dropped, and nothing in
    # the report used to let a reader check it. Now it can.
    report["without_main_package"] = [
        d for d in os.environ["WITHOUT_MAIN_PACKAGE"].splitlines() if d.strip()
    ]
    report["no_smoke"] = int(os.environ["NO_SMOKE"])
    report["without_smoke"] = [r["repo"] for r in rows if r["status"] == "no-smoke"]
if mode == "node":
    # The unit here is a PACKAGE, not a repo: several repos keep their
    # frontend in a subdirectory (argraphments/frontend, llm-bridge/ts), and
    # a repo can hold more than one. Naming the count honestly keeps anyone
    # from reading a package count against the repo count of the Go pass.
    # (No apostrophes in this block: it is embedded in a single-quoted shell
    # string, and a nested quote silently ends it.)
    report["node_version"] = os.environ["NODE_VERSION"]
    report["packages_total"] = int(os.environ["TOTAL"])
    report["unguarded_packages"] = [r["repo"] for r in rows if r["status"] == "unguarded"]
    # Packages that installed and built but declare no `check` script, so
    # this sweep executed no assertion about how they behave. Listed, not
    # counted as a failure: declaring one is how a package opts in, and a
    # guard that is red from day one is a guard people learn to ignore.
    report["without_check"] = [
        p for p in os.environ["WITHOUT_CHECK"].splitlines() if p.strip()
    ]
elif mode == "build":
    report["with_tests"] = os.environ["WITH_TESTS"] == "1"
    # Gated on the ROWS the sweep actually produced, not on with_tests. Reading the
    # flag here made the sweep-side condition unobservable: a guard stating a scope
    # for a run that executed no test wrote a report identical to one that did not,
    # so the case asserting it passed by being unable to fail.
    if os.environ["TEST_SCOPES"].strip():
        # What the test stage did not compile. `go test ./...` drops tag-gated test
        # files silently, so a per-repo scope line is what stops the green this
        # stage prints from claiming more than it measured. Every repo it ran over gets a
        # row -- including the ones with nothing unbuilt, because "no row" would
        # otherwise mean both "clean" and "never asked".
        scopes = [
            {"repo": r, "scope": s}
            for r, _, s in (
                line.partition("\t")
                for line in os.environ["TEST_SCOPES"].splitlines() if line.strip()
            )
        ]
        report["test_scope"] = scopes
        report["test_scope_stated"] = len(scopes)
        report["test_scope_unstated"] = [
            row["repo"] for row in scopes if row["scope"].startswith("UNSTATED")
        ]
        report["repos_with_unbuilt_tests"] = [
            row["repo"] for row in scopes if "did NOT build" in row["scope"]
        ]
elif mode == "nul":
    # The floor. A walk that reads nothing finds no NUL and reports a clean
    # fleet, so the count of files actually opened is the one number that tells
    # a passing verdict from a vacuous one. The status reader gates on it.
    report["files_scanned"] = int(os.environ["FILES_SCANNED"])
    # Blobs under node_modules/, dist/ or vendor/ that carry a NUL. Named, not
    # failed: every one is a compiled copy of a source file upstream, so the
    # fix is always that file and never this blob. Listing them keeps the
    # exclusion honest — a reader can see exactly what the mode chose not to
    # fail on, which is this family s rule for every other exclusion too.
    report["generated_with_nul"] = [
        {"path": p, "nul_count": int(c)}
        for p, _, c in (
            line.partition("\t") for line in os.environ["GENERATED_WITH_NUL"].splitlines() if line.strip()
        )
    ]
elif mode == "settings":
    # Go repos whose committed non-test source never imports servicesettings,
    # and so were not judged. Named, not dropped: the coverage identity counts
    # them, and a reader wants the services still reading the environment on
    # their own, which is the ones that ship a main package.
    report["without_servicesettings"] = [
        {"repo": r, "ships_main_package": m == "yes"}
        for r, _, m in (
            line.partition("\t") for line in os.environ["WITHOUT_SERVICESETTINGS"].splitlines() if line.strip()
        )
    ]
    # The floor. Zero scan tests run is zero scan tests failed, so this is the
    # number that tells a passing verdict from a vacuous one.
    report["scan_tests_passed"] = int(os.environ["SCAN_TESTS_PASSED"])
# elf carries no extra keys of its own: it neither runs tests nor a toolchain.
if mode != "smoke":
    # smoke counts coverage with no_smoke instead: a repo it cannot boot is
    # named there, and there is no separate unguarded tally to print.
    report["unguarded"] = int(os.environ["UNGUARDED"])
with open(os.environ["REPORT"], "w") as fh:
    json.dump(report, fh, indent=2)
    fh.write("\n")
'

echo
# The one line a human reads at 03:00 has to carry this, or the report key is a
# fact nobody meets at the moment they need it. Printed only when it is non-zero:
# a fleet entirely on its trunk has nothing to qualify, and a caveat that fires
# on every run is one people learn to read past.
# `sort -u`, matching the report's collapse exactly. Counting the raw lines would
# print a number larger than the report's for the same sweep — a shared sibling
# is cloned once per consumer — and two numbers for one fact is how a reader
# learns to trust neither.
off_default=$(sort -u "$RESOLVED_REFS_FILE" 2>/dev/null | awk -F'\t' '$6 == "no"' | wc -l | tr -d ' ')
resolved_total=$(sort -u "$RESOLVED_REFS_FILE" 2>/dev/null | wc -l | tr -d ' ')
ref_caveat=""
[ "${off_default:-0}" -gt 0 ] && ref_caveat=" — ⚠️ $off_default of $resolved_total clones resolved to a NON-DEFAULT branch (see resolved_refs in the report): this sweep did not build those repos' trunks"

if [ "$MODE" = "smoke" ]; then
  echo "$ok/$total binaries boot and answer from a clean clone of HEAD; $failed failing, $no_smoke with no smoke to run ($(( finished_epoch - start_epoch ))s)${ref_caveat}"
elif [ "$MODE" = "node" ]; then
  echo "$ok/$total node packages install, build and pass their declared checks from a clean clone of HEAD; $failed failing, $unguarded unguarded, ${#without_check[@]} declaring no check script ($(( finished_epoch - start_epoch ))s)${ref_caveat}"
elif [ "$MODE" = "elf" ]; then
  echo "$ok/$total repos carry no committed ELF binary at HEAD; $failed with committed binaries, $unguarded unguarded ($(( finished_epoch - start_epoch ))s)"
elif [ "$MODE" = "settings" ]; then
  echo "$ok/$total repos that import servicesettings pass their environment-read scan from a clean clone of HEAD; $failed failing, $unguarded unguarded, $scan_tests_passed scan test(s) passed, ${#without_servicesettings[@]} Go repo(s) not using the library ($(( finished_epoch - start_epoch ))s)"
elif [ "$MODE" = "nul" ]; then
  echo "$ok/$total repos carry no raw NUL byte in committed source at HEAD; $failed with a NUL, $unguarded unguarded, $files_scanned source files read, ${#generated_with_nul[@]} generated blob(s) named but not failed ($(( finished_epoch - start_epoch ))s)"
else
  echo "$ok/$total build from a clean clone of HEAD; $failed failing, $unguarded unguarded ($(( finished_epoch - start_epoch ))s)${ref_caveat}"
fi
echo "report: $REPORT"

[ "$failed" -eq 0 ]
