#!/usr/bin/env bash
# Run the Playwright e2e suite against dev in the background.
#
#   scripts/e2e-dev-background.sh [--shuffle[=SEED]] [--repeat=N] [--smoke] [spec files...] [playwright args...]
#   scripts/e2e-dev-background.sh --status
#
# Each run writes its output to e2e/runs/<timestamp>.log. e2e/full-run.log links
# to the latest one, and each finished run appends a line to e2e/runs/index.jsonl
# (start/finish time, arguments, exit code, pass/fail/flaky/skipped counts,
# failing tests with their cause and API error_id, and the tests that are new
# or fixed compared with the previous run). The PID of the active run goes to
# $PIDFILE (default e2e/full-run.pid). Stop it with:
#   kill "$(cat e2e/full-run.pid)"
#
#   scripts/e2e-dev-background.sh --status
# shows the active run (PID, spec file N of M) and the last finished run: hard
# failures with cause and first error line, flaky tests, and what is new or
# fixed compared with the run before.
#
# Failed and flaky tests: the failure reporter writes one line per test to
# e2e/runs/<timestamp>.failures.jsonl ($E2E_FAILURES_FILE), classified by the
# test's final outcome — "failed" (still failing after the retry) or "flaky"
# (failed, then passed). Only hard failures count as failed in index.jsonl
# (failed_tests); flaky ones are listed in flaky_tests. Playwright empties
# e2e/test-results/ at the start of every call, so after a spec file that
# failed, its test-results/ (traces, screenshots, videos, analysis.json) is
# copied to e2e/runs/<timestamp>/<spec>/. test-results/ itself only ever
# describes the last spec file of a run.
#
# Global setup (#2076): when a spec file's `playwright test` call fails in
# global-setup.ts (the admin login) no test runs, so neither Playwright's
# counts nor the failure reporter see it. The runner then appends a failure
# of its own for the file (project "setup", cause infrastructure) to the
# failures file; index.jsonl lists those files in setup_failed, they count as
# hard failures in failed_tests, the run diff and the infrastructure abort.
#
# Node: the worker sources e2e/bin/node-env.sh (#2075), so node/npx come from
# PATH or from nvm, whichever has the version in e2e/.nvmrc.
#
# Causes (printed per failure and stored in index.jsonl):
#   infrastructure  the admin CLI, API or admin socket failed, not the page
#   timeout         a test or wait ran out of time
#   strict-mode     a locator matched several elements (a test bug)
#   assertion       the page or API did not match the expectation
#
# Health: before each spec file the API (/api/v1/health) and the admin socket
# are checked, retried three times 10 s apart. A file whose check fails is
# skipped and recorded as an infrastructure failure. A file that produces three
# infrastructure failures in a row ends the round; a run with three failed
# health checks in a row stops at once. Either way the exit code is 3.
#
# --shuffle runs each spec file in its own `playwright test` call, in a random
# order drawn from SEED (default: the current time; printed at the top of the
# log so an order can be replayed). Playwright itself always runs files in
# alphabetical order and cannot shuffle, so this is the only way to randomise
# across files. Order within a file is unchanged.
#
# --repeat=N runs the whole set N times in a row. With --shuffle, round i uses
# seed SEED+i, so each round has its own order and the set can still be replayed.
#
# --smoke runs a quick check of the dev instance: the @smoke-tagged tests of
# every spec file, plus the public-pages sweep (public-pages-js-errors.spec.ts)
# in full. Use it after a deploy to dev. It ignores explicit spec files.
#
# Spec files given as arguments are the set to run; without any, the whole
# suite is used. Other arguments are passed to `npx playwright test`, e.g.
#   scripts/e2e-dev-background.sh --shuffle=42 --repeat=3 --project=desktop
#   scripts/e2e-dev-background.sh --smoke --project=desktop
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
runs="$root/e2e/runs"
index="$runs/index.jsonl"
# Set by the launcher for each run; the default only matters for --status
# and for a worker started by hand.
failures="${E2E_FAILURES_FILE:-$root/e2e/test-results/failures.jsonl}"

# Appends one summary line for the run in $E2E_RUN_LOG to $index, then prints
# the tests that are new or fixed compared with the previous record (into the
# log). Args: exit code.
record_run() {
  python3 - "$E2E_RUN_LOG" "$index" "$1" "$E2E_RUN_ARGS" "$E2E_RUN_STARTED" "$failures" <<'PY'
import datetime, json, os, re, sys

log, index, exit_code, args, started, failures_path = sys.argv[1:7]
counts = {"passed": 0, "failed": 0, "flaky": 0, "skipped": 0}
with open(log, errors="replace") as f:
    for line in f:
        m = re.match(r"^  (\d+) (passed|failed|flaky|skipped)\b", line)
        if m:
            counts[m.group(2)] += int(m.group(1))

# One entry per failed or flaky test, from the reporter's sidecar. The
# "N) title" lines of the log are not used: they include flaky tests.
details = []
if os.path.exists(failures_path):
    with open(failures_path) as f:
        details = [json.loads(l) for l in f if l.strip()]
hard = [d for d in details if d.get("outcome", "failed") == "failed"]
flaky = [d for d in details if d.get("outcome") == "flaky"]
setup_failed = sorted({d["spec"] for d in hard if d.get("project") == "setup" and d.get("spec")})

def key(d):
    return f'{d["project"]} {d["title"]}'

def hard_keys(record):
    # Records from before #2052 have no outcome; all their entries were failures.
    return {key(d) for d in record.get("failures", []) if d.get("outcome", "failed") == "failed"}

previous = None
if os.path.exists(index):
    with open(index) as f:
        for l in f:
            if l.strip():
                previous = json.loads(l)

now_failing = {key(d) for d in hard}
new, fixed = [], []
if previous is None or "failures" not in previous:
    print("\nrun diff: no previous run with failure details to compare with")
else:
    before = hard_keys(previous)
    new = sorted(now_failing - before)
    fixed = sorted(before - now_failing)
    print(f"\nrun diff vs {previous['finished']} (exit {previous['exit']}):")
    print(f"  new failures: {len(new)}" + "".join(f"\n    + {k}" for k in new))
    print(f"  fixed since then: {len(fixed)}" + "".join(f"\n    - {k}" for k in fixed))
    if not new and not fixed:
        print("  no change in the set of failing tests")

causes = {}
for d in hard:
    causes[d["cause"]] = causes.get(d["cause"], 0) + 1
if causes:
    print("causes: " + ", ".join(f"{k} {v}" for k, v in sorted(causes.items())))
if flaky:
    print(f"flaky: {len(flaky)}" + "".join(f"\n    ~ {key(d)}" for d in flaky))
if setup_failed:
    print(f"global setup failed, no tests ran: {len(setup_failed)}" + "".join(f"\n    ! {s}" for s in setup_failed))

artifacts = os.path.splitext(log)[0]
record = {
    "started": started,
    "finished": datetime.datetime.now().astimezone().isoformat(timespec="seconds"),
    "args": args,
    "exit": int(exit_code),
    "log": log,
    **counts,
    "failed_tests": sorted(now_failing),
    "flaky_tests": sorted(key(d) for d in flaky),
    "setup_failed": setup_failed,
    "new_failures": new,
    "fixed": fixed,
    "causes": causes,
    "failures": details,
    "artifacts": artifacts if os.path.isdir(artifacts) else None,
}
with open(index, "a") as f:
    f.write(json.dumps(record) + "\n")
PY
}

# True when the API answers its health endpoint and the admin socket exists.
# Args: none. Uses $API_URL and $ADMIN_SOCKET from the worker environment.
healthy() {
  # The admin socket is checked by asking it a read-only question through the
  # admin CLI, with the same sudo rule the suite uses (seed.ts). A plain
  # `test -S` needs sudo for a path the sudo rule does not allow, so it always
  # failed; list-orgs proves both that the socket answers and that the CLI works.
  local cli=("$ADMIN_CLI" --socket "$ADMIN_SOCKET" list-orgs)
  if [[ "${ADMIN_NO_SUDO:-}" != "1" ]]; then cli=(sudo -n "${cli[@]}"); fi
  curl -fsS -m 5 "$API_URL/api/v1/health" >/dev/null 2>&1 && "${cli[@]}" >/dev/null 2>&1
}

# Retries healthy() three times, 10 s apart. Returns 1 if it never passes.
wait_healthy() {
  local attempt
  for attempt in 1 2 3; do
    if healthy; then return 0; fi
    echo "health check failed (attempt $attempt/3): API $API_URL or socket $ADMIN_SOCKET"
    [[ $attempt -lt 3 ]] && sleep 10
  done
  return 1
}

# Number of infrastructure-cause hard failures recorded so far in this run.
infra_count() {
  # The reporter writes compact JSON (no space after the colon), outcome
  # right before cause; flaky tests don't count.
  if [[ -f "$failures" ]]; then grep -c '"outcome":"failed","cause":"infrastructure"' "$failures" || true; else echo 0; fi
}

# Appends a failure for a spec file whose global setup failed (no test ran,
# so the reporter wrote nothing). Same compact JSON as the reporter, outcome
# right before cause, so infra_count() counts it. Args: spec file, its output.
record_setup_failure() {
  python3 - "$1" "$2" "$failures" <<'PY2'
import json, re, sys
spec, out, path = sys.argv[1:4]
text = open(out, errors="replace").read()
text = re.sub(r"\x1b\[[0-9;]*m", "", text)
err = next((l.strip() for l in text.splitlines() if re.search(r"Error\b", l)), "global setup failed")
rec = {"title": f"{spec} (global setup)", "project": "setup", "outcome": "failed",
       "cause": "infrastructure", "error_id": None, "error": err[:300], "spec": spec,
       "location": "e2e/global-setup.ts"}
with open(path, "a") as f:
    f.write(json.dumps(rec, separators=(",", ":"), ensure_ascii=False) + "\n")
PY2
  echo "global setup failed for $1: recorded as an infrastructure failure"
}

# Copies test-results/ of the spec file that just failed to
# runs/<stamp>/[r<round>-]<spec>/, before the next call empties it.
# Args: spec file, round.
keep_artifacts() {
  local name dest
  name="$(basename "$1" .spec.ts)"
  [[ $repeat -gt 1 ]] && name="r$2-$name"
  dest="$E2E_RUN_ARTIFACTS/$name"
  mkdir -p "$dest"
  cp -a test-results/. "$dest/" 2>/dev/null || true
  echo "artifacts of $1 kept in $dest"
}

# --status: the active run and the last finished one.
show_status() {
  local pidfile="${PIDFILE:-$root/e2e/full-run.pid}"
  if [[ -f "$pidfile" ]] && kill -0 "$(cat "$pidfile")" 2>/dev/null; then
    local log
    log="$(readlink -f "$root/e2e/full-run.log")"
    python3 - "$(cat "$pidfile")" "$log" <<'PY'
import re, sys
pid, log = sys.argv[1:3]
total, done, current, rnd = 0, 0, "", ""
with open(log, errors="replace") as f:
    for line in f:
        m = re.match(r"^=== round (\d+/\d+).*?\((\d+) files", line)
        if m:
            rnd, total, done = m.group(1), int(m.group(2)), 0
            continue
        m = re.match(r"^== (?:SKIP )?(\S+)", line)
        if m:
            done += 1
            current = m.group(1).rstrip(":")
print(f"running: PID {pid}, round {rnd or '?'}, spec file {done}/{total}: {current}")
print(f"log: {log}")
PY
  else
    echo "no active run"
  fi
  if [[ ! -s "$index" ]]; then
    echo "no finished run recorded"
    return 0
  fi
  python3 - "$index" <<'PY'
import json, sys
records = [json.loads(l) for l in open(sys.argv[1]) if l.strip()]
r = records[-1]
print(f"\nlast finished run: {r['started']} → {r['finished']}, exit {r['exit']}, args: {r['args'] or '-'}")
print(f"  passed {r.get('passed', 0)}, failed {r.get('failed', 0)}, flaky {r.get('flaky', 0)}, skipped {r.get('skipped', 0)}")
print(f"  log: {r['log']}")
if r.get("artifacts"):
    print(f"  artifacts: {r['artifacts']}")
details = r.get("failures", [])
setup = [d for d in details if d.get("project") == "setup"]
hard = [d for d in details if d.get("outcome", "failed") == "failed" and d.get("project") != "setup"]
flaky = [d for d in details if d.get("outcome") == "flaky"]
if setup:
    print(f"\nglobal setup failed, no tests ran: {len(setup)} spec file(s)")
    for d in setup:
        print(f"  ! {d.get('spec', d['title'])}")
        if d.get("error"):
            print(f"      {d['error']}")
print(f"\nhard failures: {len(hard)}")
if not details and r.get("failed", 0) + r.get("flaky", 0) > 0:
    print("  (no per-test details recorded for this run)")
for d in hard:
    print(f"  ✘ [{d['cause']}] [{d['project']}] {d['title']}")
    if d.get("error"):
        print(f"      {d['error']}")
    if d.get("error_id"):
        print(f"      API error_id {d['error_id']}")
print(f"flaky: {len(flaky)}")
for d in flaky:
    print(f"  ~ [{d['cause']}] [{d['project']}] {d['title']}")
if "new_failures" in r:
    print(f"\nvs the run before: {len(r['new_failures'])} new, {len(r['fixed'])} fixed")
    for k in r["new_failures"]:
        print(f"  + {k}")
    for k in r["fixed"]:
        print(f"  - {k}")
PY
}

if [[ "${1:-}" == "--status" ]]; then
  show_status
  exit 0
fi

if [[ "${1:-}" == "--worker" ]]; then
  shift
  cd "$root/e2e"
  # node/npx from PATH or nvm (#2075); without a usable node nothing can run.
  # shellcheck source=../e2e/bin/node-env.sh
  if ! . "$root/e2e/bin/node-env.sh"; then
    echo "EXIT 2"
    exit 2
  fi

  # The public dev URL. dev.balfolk.jetzt resolves to this machine and nginx
  # proxies it to the local web frontend. The web's admin CSRF check compares
  # the browser's Origin host with the configured domain (dev: dev.balfolk.jetzt),
  # so the suite must browse the same host. Any other origin (localhost,
  # 127.0.0.1) gets every admin save rejected with 403 (CSRF_BLOCK in the web
  # log), and the save never redirects. Set BASE_URL to override.
  export BASE_URL="${BASE_URL:-https://dev.balfolk.jetzt}"
  export API_URL=http://127.0.0.1:8000
  export ADMIN_CLI=/usr/lib/dansal/dev/dansal_admin
  export ADMIN_SOCKET=/var/lib/dansal/dev/dansal.sock
  export DANSAL_MAIL_FILE=/var/lib/dansal-e2e-mail/dansal-e2e-mail.mbox

  shuffle=""
  repeat=1
  smoke=0
  files=()
  opts=()
  for arg in "$@"; do
    case "$arg" in
      --shuffle) shuffle="$(date +%s)" ;;
      --shuffle=*) shuffle="${arg#--shuffle=}" ;;
      --repeat=*) repeat="${arg#--repeat=}" ;;
      --smoke) smoke=1 ;;
      -*) opts+=("$arg") ;;
      *) files+=("$arg") ;;
    esac
  done
  if ! [[ "$repeat" =~ ^[1-9][0-9]*$ ]]; then
    echo "--repeat must be a positive integer, got: $repeat" >&2
    exit 2
  fi

  mkdir -p test-results "$(dirname "$failures")"
  : > "$failures"
  export E2E_FAILURES_FILE="$failures"
  E2E_RUN_ARTIFACTS="${E2E_RUN_ARTIFACTS:-$runs/manual-$(date +%Y%m%d-%H%M%S)}"

  if [[ $smoke -eq 1 ]]; then
    # Every spec with a @smoke test, plus the public-pages sweep (run in full).
    mapfile -t files < <(grep -rl '@smoke' tests --include='*.spec.ts' | sort)
    files+=(tests/journeys/public-pages-js-errors.spec.ts)
    mapfile -t files < <(printf '%s\n' "${files[@]}" | sort -u)
  elif [[ ${#files[@]} -eq 0 ]]; then
    mapfile -t files < <(find tests -name '*.spec.ts' | sort)
  fi

  # Order for one round. Seeded from $1 so a round can be replayed.
  order_for() {
    printf '%s\n' "${files[@]}" | python3 -c '
import random, sys
files = [l.rstrip("\n") for l in sys.stdin if l.strip()]
random.Random(sys.argv[1]).shuffle(files)
print("\n".join(files))
' "$1"
  }

  # Extra playwright args for one file. In smoke mode a spec runs only its
  # @smoke tests, except the public-pages sweep, which runs in full.
  file_opts() {
    if [[ $smoke -eq 1 && "$1" != *public-pages-js-errors* ]]; then
      echo "--grep @smoke"
    fi
  }

  # No --reporter flag: the config's reporters (list, json, metrics, failure
  # summary) run as written. Passing --reporter would replace them all.
  overall=0
  consecutive_down=0
  for ((round = 1; round <= repeat; round++)); do
    if [[ -n "$shuffle" ]]; then
      seed=$((shuffle + round - 1))
      mapfile -t order < <(order_for "$seed")
      echo "=== round $round/$repeat, shuffle seed $seed (${#order[@]} files)"
      printf '  %s\n' "${order[@]}"
    else
      order=("${files[@]}")
      echo "=== round $round/$repeat (${#order[@]} files, alphabetical)"
    fi

    round_rc=0
    consecutive_infra=0
    for f in "${order[@]}"; do
      if ! wait_healthy; then
        consecutive_down=$((consecutive_down + 1))
        echo "== SKIP $f: API or admin socket down (${consecutive_down} in a row)"
        if [[ $consecutive_down -ge 3 ]]; then
          echo "ABORT: API or admin socket down for 3 health checks in a row"
          echo "EXIT 3"
          record_run 3
          exit 3
        fi
        round_rc=3
        continue
      fi
      consecutive_down=0

      echo "== $f"
      before=$(infra_count)
      # The output also goes to a temp file, to tell a global-setup failure
      # (no test ran) from test failures (#2076).
      spec_out="$(mktemp)"
      # shellcheck disable=SC2046
      npx playwright test "$f" --workers=1 $(file_opts "$f") "${opts[@]}" 2>&1 | tee "$spec_out" && rc=0 || rc=${PIPESTATUS[0]}
      if [[ $rc -ne 0 ]]; then
        round_rc=$rc
        if grep -q 'at globalSetup' "$spec_out"; then
          record_setup_failure "$f" "$spec_out"
        fi
        keep_artifacts "$f" "$round"
      fi
      rm -f "$spec_out"

      # Three files in a row that failed on infrastructure mean the instance is
      # not usable: stop the round rather than run the rest into the same wall.
      if [[ $(infra_count) -gt $before ]]; then
        consecutive_infra=$((consecutive_infra + 1))
      else
        consecutive_infra=0
      fi
      if [[ $consecutive_infra -ge 3 ]]; then
        echo "ABORT: 3 files in a row failed on infrastructure (admin CLI, API or socket)"
        round_rc=3
        break
      fi
    done
    echo "=== round $round/$repeat exit $round_rc"
    if [[ $round_rc -ne 0 ]]; then overall=$round_rc; fi
    if [[ $consecutive_infra -ge 3 ]]; then break; fi
  done
  echo "EXIT $overall"
  record_run "$overall"
  exit "$overall"
fi

PIDFILE="${PIDFILE:-$root/e2e/full-run.pid}"
if [[ -f "$PIDFILE" ]] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
  echo "already running as PID $(cat "$PIDFILE")" >&2
  exit 1
fi

mkdir -p "$runs"
stamp="$(date +%Y%m%d-%H%M%S)"
LOG="${LOG:-$runs/$stamp.log}"
ln -sfn "$LOG" "$root/e2e/full-run.log"

export E2E_RUN_LOG="$LOG"
export E2E_FAILURES_FILE="${LOG%.log}.failures.jsonl"
export E2E_RUN_ARTIFACTS="${LOG%.log}"
export E2E_RUN_ARGS="$*"
export E2E_RUN_STARTED="$(date --iso-8601=seconds)"

nohup "$0" --worker "$@" > "$LOG" 2>&1 &

echo $! > "$PIDFILE"
echo "started PID $(cat "$PIDFILE"), log: $LOG"
