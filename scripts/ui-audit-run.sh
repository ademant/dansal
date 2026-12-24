#!/usr/bin/env bash
# Run ui-audit (responsive layout auditor) against a dansal instance.
# Config: ui-audit.toml (repo root). Output: .ui-audit/<name>/ (gitignored).
#
#   scripts/ui-audit-run.sh public  [name]     public routes, anonymous
#   scripts/ui-audit-run.sh auth    [name]     signed in (crawls /admin, /dashboard, /settings)
#   scripts/ui-audit-run.sh forms   [name]     signed in, admin new/edit forms + settings + suggest
#   scripts/ui-audit-run.sh login               interactive: sign in once, saves .ui-audit/auth.json
#   scripts/ui-audit-run.sh verify  OLD NEW    fixed / introduced / persistent between two runs
#
# Env: BASE_URL (default from ui-audit.toml), BROWSERS (default chromium;
# chromium,webkit for Safari's engine), EXTRA (more ui-audit audit args,
# e.g. "--route /admin/stats --fast").
set -euo pipefail
cd "$(dirname "$0")/.."

AUTH=.ui-audit/auth.json
mode=${1:-}
stamp=$(date +%Y%m%d-%H%M)
browsers=${BROWSERS:-chromium}
base_args=(--browsers "$browsers")
[[ -n ${BASE_URL:-} ]] && base_args+=(--base-url "$BASE_URL")
read -r -a extra <<<"${EXTRA:-}"

need_auth() {
  [[ -s $AUTH ]] || { echo "no $AUTH — run: scripts/ui-audit-run.sh login" >&2; exit 1; }
}

# First id of a public API list, for the edit-form routes.
first_id() {
  local base=${BASE_URL:-$(sed -n 's/^base_url *= *"\(.*\)"/\1/p' ui-audit.toml)}
  curl -fsS "$base/api/v1/$1?limit=1" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)[0]["id"])'
}

case $mode in
  public)
    out=.ui-audit/${2:-public-$stamp}
    ui-audit audit "${base_args[@]}" --output "$out" "${extra[@]}" ;;
  auth)
    need_auth
    out=.ui-audit/${2:-auth-$stamp}
    ui-audit audit "${base_args[@]}" --storage-state "$AUTH" --output "$out" "${extra[@]}" ;;
  forms)
    need_auth
    out=.ui-audit/${2:-forms-$stamp}
    routes=(/settings /events/suggest
      /admin/events/new /admin/locations/new /admin/organizations/new
      /admin/musicians/new /admin/series/new /admin/fetchurls/new
      "/admin/events/$(first_id events)/edit"
      "/admin/locations/$(first_id locations)/edit"
      "/admin/organizations/$(first_id organizations)/edit"
      "/admin/musicians/$(first_id musicians)/edit")
    rargs=(); for r in "${routes[@]}"; do rargs+=(--route "$r"); done
    ui-audit audit "${base_args[@]}" --storage-state "$AUTH" --output "$out" "${rargs[@]}" "${extra[@]}" ;;
  login)
    ui-audit login ${BASE_URL:+--base-url "$BASE_URL"} --path /login --save "$AUTH"
    chmod 600 "$AUTH"; exit 0 ;;
  verify)
    [[ $# -eq 3 ]] || { echo "usage: $0 verify OLD_RUN_DIR NEW_RUN_DIR" >&2; exit 2; }
    ui-audit verify "$2" "$3" --output "$3"; exit 0 ;;
  *)
    sed -n '2,13p' "$0" | sed 's/^# \{0,1\}//'; exit 2 ;;
esac

echo; ui-audit show "$out"
