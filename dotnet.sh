#!/usr/bin/env bash
# dotnet helper for this repo (build / run / test) - the server is `MechServer.csproj`
# in this directory, so `./dotnet.sh build` from anywhere works.
#
# Two things this script owns.
#
# 1. **The SDK comes from `flake.nix`.** `./nix.sh build .#dotnet` resolves it
#    (10.0.404, pinned by `flake.lock`), so the box needs no dotnet in $PATH and
#    two machines build with the same SDK. `MECH_DOTNET` overrides the
#    executable, for a system-wide install or a CI image: `dev.sh` exports the
#    path it resolved, so a session it started never calls nix again.
#
# 2. **dotnet's own state lives in the project.** dotnet writes first-run
#    sentinels into $HOME and a mkdtemp under XDG_RUNTIME_DIR before it reads the
#    project, and a box can have both read-only - a bare `dotnet build` dies with
#    EROFS before it reads the project. All of that state is kept in
#    `.dotnet_tmp/` at the repo root (gitignored), which also survives between
#    sessions unlike /tmp.
#
#   ./dotnet.sh build
#   ./dotnet.sh run -- --port 8010            (battle mode)
#   ./dotnet.sh run -- --port 8011 --range    (weapon range)
#
# Extra env is passed straight through (MECH_DEBUG=1, MECH_LOG_LEVEL=DEBUG, ...).
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# the sandbox already exports XDG_RUNTIME_DIR=/run/user/1000, which is read
# only - a `${VAR:-default}` would keep it, so these are set unconditionally
export DOTNET_CLI_HOME=$root/.dotnet_tmp/home
export NUGET_PACKAGES=$root/.dotnet_tmp/nuget
export XDG_RUNTIME_DIR=$root/.dotnet_tmp/run
export TMPDIR=$root/.dotnet_tmp/tmp
export DOTNET_SKIP_FIRST_TIME_EXPERIENCE=1
export DOTNET_NOLOGO=1
export DOTNET_CLI_TELEMETRY_OPTOUT=1
mkdir -p "$DOTNET_CLI_HOME" "$NUGET_PACKAGES" "$XDG_RUNTIME_DIR" "$TMPDIR"
chmod 700 "$XDG_RUNTIME_DIR" 2>/dev/null || true

dotnet=${MECH_DOTNET:-}
if [ -z "$dotnet" ]; then
  # `.nix_tmp/` remembers the resolved store path, so this costs an evaluation
  # the first time and nothing afterwards
  . "$root/nix.sh"
  dotnet="$(mech_nix_path dotnet)/bin/dotnet"
fi

cd "$root"
exec "$dotnet" "$@"
