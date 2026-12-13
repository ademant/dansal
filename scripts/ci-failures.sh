#!/usr/bin/env bash
# ci-failures.sh — summarize why a GitHub Actions run failed.
#
# Usage:
#   scripts/ci-failures.sh <run-id>
#   scripts/ci-failures.sh <tag|branch>       # latest release.yml run for it
#   scripts/ci-failures.sh <ref> <workflow>   # e.g. main e2e.yml, v1.8.4 security.yml
#
# For every failed job: the failed step and, from the job log,
#   - Playwright: the summary counts, each test that still failed after its
#     retry ("✘ FAILED") and the error lines of those failures;
#   - go test: the --- FAIL lines with their *_test.go messages and panics;
#   - anything else: the last ##[error] lines.
# Reads logs per job through the API, so it also works while the run is still
# in progress (gh run view --log-failed only works on completed runs).
set -euo pipefail

repo=$(gh repo view --json nameWithOwner -q .nameWithOwner)
arg=${1:?usage: ci-failures.sh <run-id|tag|branch> [workflow]}
workflow=${2:-release.yml}

if [[ $arg =~ ^[0-9]+$ ]]; then
  run=$arg
else
  run=$(gh run list --workflow "$workflow" --branch "$arg" --limit 1 --json databaseId -q '.[0].databaseId')
  [[ -n $run ]] || { echo "no $workflow run for $arg" >&2; exit 1; }
fi

gh run view "$run" --json displayTitle,headBranch,event,status,conclusion,createdAt,url \
  -q '"run \(.url)\n\(.event) \(.headBranch) — \(.displayTitle)\nstarted \(.createdAt): \(.status) \(.conclusion)"'
echo

failed=$(gh api "repos/$repo/actions/runs/$run/jobs?per_page=100" \
  -q '.jobs[] | select(.conclusion == "failure") | "\(.id)\t\(.name)"')
if [[ -z $failed ]]; then
  gh api "repos/$repo/actions/runs/$run/jobs?per_page=100" -q '.jobs[] | "  \(.name): \(.status) \(.conclusion // "")"'
  echo; echo "no failed jobs"
  exit 0
fi

tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
while IFS=$'\t' read -r id name; do
  echo "=== $name"
  gh api "repos/$repo/actions/jobs/$id" -q '.steps[] | select(.conclusion == "failure") | "  failed step: \(.name)"'
  # Strip the timestamp prefix and colour codes.
  gh api "repos/$repo/actions/jobs/$id/logs" 2>/dev/null \
    | sed -E 's/^[0-9T:.-]+Z //; s/\x1b\[[0-9;]*m//g' > "$tmp" || true
  if grep -q '✘ FAILED' "$tmp"; then
    grep -E '^\s+[0-9]+ (failed|flaky|passed|skipped)' "$tmp" | tail -4 | sed 's/^ */  /'
    echo "  still failing after retry:"
    grep -E '✘ FAILED' "$tmp" | sed -E 's/.*› journeys\//    /' | sort -u
    echo "  errors:"
    grep -A4 '✘ FAILED' "$tmp" | grep -E '^\s+Error:' | cut -c1-240 | sort | uniq -c | sed 's/^ */    /'
  elif grep -qE '^--- FAIL|^panic:' "$tmp"; then
    grep -E '^\s*--- FAIL|_test\.go:[0-9]+:|^panic:|^FAIL\s' "$tmp" | head -30 | sed 's/^/  /'
  else
    grep -E '##\[error\]' "$tmp" | tail -8 | sed 's/^/  /'
  fi
  echo
done <<< "$failed"
