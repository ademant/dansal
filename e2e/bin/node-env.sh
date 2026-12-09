# shellcheck shell=bash
# Source this file (". e2e/bin/node-env.sh") to get node/npx on PATH for the
# e2e suite, on any host (#2075):
#   1. node from PATH, if it is at least the version in e2e/.nvmrc;
#   2. otherwise nvm, from $NVM_DIR, $XDG_CONFIG_HOME/nvm, ~/.config/nvm or
#      ~/.nvm (first one with nvm.sh): its default alias, else the newest
#      installed node, else exactly the e2e/.nvmrc version;
#   3. otherwise it prints what it checked and returns 1.
# Sourced, so it only returns; the caller decides whether to stop.

_e2e_node_env() {
  local here nvmrc min dir
  here="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  nvmrc="$here/.nvmrc"
  min="$(tr -d ' \n\r' < "$nvmrc" 2>/dev/null || true)"
  min="${min#v}"
  [[ -n "$min" ]] || min="20.9.0"

  # True when the node on PATH is at least $min (major.minor.patch).
  _e2e_node_ok() {
    command -v node >/dev/null 2>&1 && command -v npx >/dev/null 2>&1 || return 1
    node -e '
      const want = process.argv[1].split(".").map(Number);
      const have = process.versions.node.split(".").map(Number);
      for (let i = 0; i < 3; i++) {
        if ((have[i] || 0) !== (want[i] || 0)) process.exit((have[i] || 0) > (want[i] || 0) ? 0 : 1);
      }
    ' "$min"
  }

  if _e2e_node_ok; then return 0; fi

  local checked=()
  for dir in "${NVM_DIR:-}" "${XDG_CONFIG_HOME:-}/nvm" "$HOME/.config/nvm" "$HOME/.nvm"; do
    [[ -z "$dir" || "$dir" == "/nvm" ]] && continue
    checked+=("$dir")
    if [[ -s "$dir/nvm.sh" ]]; then
      export NVM_DIR="$dir"
      # shellcheck disable=SC1091
      . "$dir/nvm.sh" >/dev/null 2>&1
      # .nvmrc holds a minimum, nvm treats a version as exact: try the
      # default alias, the newest installed node, then the exact minimum.
      local v
      for v in default node "$min"; do
        nvm use "$v" >/dev/null 2>&1 && _e2e_node_ok && return 0
      done
      break
    fi
  done

  echo "e2e: need node >= $min (e2e/.nvmrc). Found: $(node --version 2>/dev/null || echo 'no node on PATH');" \
    "nvm looked for in: ${checked[*]:-none}. Install node >= $min or nvm (then: nvm install $min)." >&2
  return 1
}

_e2e_node_env
_e2e_node_env_rc=$?
unset -f _e2e_node_env _e2e_node_ok
return "$_e2e_node_env_rc" 2>/dev/null || exit "$_e2e_node_env_rc"
