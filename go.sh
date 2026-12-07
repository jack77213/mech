#!/usr/bin/env bash
# go helper for this repo: the WebTransport proxy is the Go module in `quic/`.
#
#   ./go.sh build                 # the client in assets/ goes into quic/static/, then go build -> ./mech-wt
#   ./go.sh test                  # go test ./...
#   ./go.sh vet                   # go vet ./...
#   ./go.sh <anything else>       # go <anything else>, run in quic/ (tidy, fmt, ...)
#
# Three things this script owns.
#
# 1. **The toolchain comes from `flake.nix`.** `./nix.sh build .#go` resolves it,
#    pinned by `flake.lock`, so the proxy builds with the same Go on every box.
#    `MECH_GO` overrides the executable, for a Go that is installed already.
#
# 2. **Go's own state lives in the project.** The module cache and the build
#    cache default to $HOME (`~/go/pkg/mod`, `~/.cache/go-build`), and a box can
#    have $HOME read only - a bare `go build` then dies before it reads go.mod.
#    Both are `.go_tmp/` at the repo root (gitignored), like `.dotnet_tmp/`.
#
# 3. **The binary is one static file.** cgo is off, so `mech-wt` carries no
#    libc from the machine that built it.
#
# `build` needs the compiled client: the proxy embeds `assets/` (`go:embed` reads
# files under its own directory, so the build copies them to `quic/static/`
# first). `./dev.sh build` makes them.
#
# The Go proxy (`GOPROXY`, `GOSUMDB`, ...) and every other variable are passed
# straight through from the environment.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
state="$root/.go_tmp"

export GOCACHE="$state/cache"
export GOMODCACHE="$state/mod"
export GOPATH="$state"
export GOTOOLCHAIN=local
export CGO_ENABLED=0
mkdir -p "$GOCACHE" "$GOMODCACHE"

go=${MECH_GO:-}
if [ -z "$go" ]; then
  # `.nix_tmp/` remembers the resolved store path, so this costs an evaluation
  # the first time and nothing afterwards
  . "$root/nix.sh"
  go="$(mech_nix_path go)/bin/go"
fi

# The compiled client, copied to where `go:embed` can read it. The copy is a
# mirror: a file that left `assets/` leaves `quic/static/` too.
sync_assets() {
  local src="$root/assets" dst="$root/quic/static"
  if [ ! -f "$src/index.html" ]; then
    echo "go.sh: no client in assets/ - build it first: ./dev.sh build" >&2
    exit 1
  fi
  mkdir -p "$dst"
  find "$dst" -mindepth 1 ! -name .keep -delete
  cp -R "$src/." "$dst/"
}

case "${1:-}" in
  build)
    shift
    sync_assets
    cd "$root/quic"
    exec "$go" build -trimpath -o "$root/mech-wt" "$@" .
    ;;
  test|vet)
    cmd=$1
    shift
    cd "$root/quic"
    exec "$go" "$cmd" "$@" ./...
    ;;
  *)
    cd "$root/quic"
    exec "$go" "$@"
    ;;
esac
