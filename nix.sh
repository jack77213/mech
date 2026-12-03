#!/usr/bin/env bash
# The nix wrapper: where every tool this repo runs comes from.
#
#   ./nix.sh develop                      # a shell with dotnet, node, go, bwrap
#   ./nix.sh build .#node --no-link       # anything nix itself understands
#
# Sourced, it is the resolver the other wrappers use:
#
#   . ./nix.sh
#   "$(mech_nix_path dotnet)/bin/dotnet" --version
#   PATH="$(mech_nix_bin node):$PATH"
#
# `flake.nix` pins nixpkgs once (`flake.lock`), and each tool is its own
# attribute, so a wrapper asks for exactly the tool it needs: `npm.sh` never
# builds the SDK and `dotnet.sh` never builds node.
#
# Two things this script owns, the same two `dotnet.sh` owns for the SDK: nix
# writes its evaluation cache under $HOME and unpacks into $TMPDIR, and a box
# can have both read-only - so both live under `.nix_tmp/` (gitignored).
# Resolved store paths are remembered there too, keyed by the lock file, so a
# second call in the same build costs no evaluation.
#
# A wrapper's tool is overridden one at a time - `MECH_DOTNET`, `MECH_NODE_BIN`,
# `MECH_BWRAP_BIN` - so a machine with a toolchain already installed skips the
# store for that tool.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
_state="$root/.nix_tmp"

# the flags a machine with `flakes` off in nix.conf still needs
mech_nix() {
  nix --extra-experimental-features 'nix-command flakes' "$@"
}

# nix keeps three caches under `$XDG_CACHE_HOME` (the fetched inputs, the
# evaluation results and the git mirror), so moving it into the repo would throw
# them away on every fresh checkout and re-download nixpkgs. They stay where they
# are; only a box whose `$HOME` is read-only gets the repo-local copy, which is
# the same trade `dotnet.sh` makes for the SDK's own state.
mech_nix_env() {
  local cache=${XDG_CACHE_HOME:-${HOME:-/nonexistent}/.cache}
  local tmp=${TMPDIR:-/tmp}
  mkdir -p "$cache" 2>/dev/null || true
  mkdir -p "$tmp" 2>/dev/null || true
  if [ ! -w "$cache" ]; then
    export XDG_CACHE_HOME="$_state/cache"
    mkdir -p "$XDG_CACHE_HOME"
  fi
  if [ ! -w "$tmp" ]; then
    export TMPDIR="$_state/tmp"
    mkdir -p "$TMPDIR"
  fi
}

# the cache key is the lock file: repinning nixpkgs re-resolves, and a path that
# is still in the store is reused as it is (a collected path falls through)
mech_nix_key() {
  [ -f "$root/flake.lock" ] || return 0
  cksum "$root/flake.lock" | awk '{ print $1 "-" $2 }'
}

# `mech_nix_path <attr>`: the store path of `packages.<system>.<attr>`
mech_nix_path() {
  local attr=${1:?mech_nix_path: an attribute is required}
  local cache="$_state/attr/$attr.$(mech_nix_key)"
  if [ -s "$cache" ]; then
    local cached
    cached=$(cat "$cache")
    if [ -e "$cached" ]; then
      printf '%s\n' "$cached"
      return 0
    fi
  fi
  mech_nix_env
  local out
  # `^out` selects the package's main output: the SDK also carries a `-man`
  # output, and `--print-out-paths` would print both
  out=$(cd "$root" && mech_nix build --no-link --print-out-paths ".#$attr^out")
  mkdir -p "$_state/attr"
  printf '%s\n' "$out" > "$cache"
  printf '%s\n' "$out"
}

# `mech_nix_bin <attr>`: that path's `bin/`, for PATH
mech_nix_bin() {
  mech_nix_path "$1" | sed 's|$|/bin|'
}

# executed (not sourced): pass everything to nix, in this repo, with the state
# directory set up
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  mech_nix_env
  cd "$root"
  # a shell function, so no `exec` (it would have to be a binary)
  mech_nix "$@"
fi
