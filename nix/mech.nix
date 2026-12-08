# MECH as one closure: the game server, the WebTransport proxy with the compiled
# client embedded, and the .NET runtime the server runs on.
#
#   ./nix.sh build .#mech        # -> ./result
#   result/bin/MechServer --host 127.0.0.1 --port 8010
#   result/bin/mech-wt --listen :6802 --upstream ws://127.0.0.1:8010/ws \
#                           --cert fullchain.pem --key privkey.pem
#
# The result carries every path the two programs load at run time, so the
# closure runs on a machine with nix and nothing else installed: no dotnet,
# node or go. Three derivations build it, each with the tool the wrappers
# (`dev.sh`, `go.sh`, `dotnet.sh`) take from `flake.nix`, from the one tree
# the version is read from. The handbook is docs/dev/webtransport.md.
{ lib
, symlinkJoin
, buildNpmPackage
, buildGoModule
, buildDotnetModule
, nodejs_26
, dotnet-sdk_10
,
}:

let
  # `MechServer.csproj` is the single source of the version; the client's
  # build reads the same element
  version = lib.head (
    lib.match ".*<Version>([^<]+)</Version>.*" (
      lib.replaceStrings [ "\n" ] [ " " ] (builtins.readFile ../MechServer.csproj)
    )
  );

  # The compiled client: what `./dev.sh build` writes to assets/. The source is
  # `frontend/` alone: `webpack.config.js` reads ../MechServer.csproj and
  # writes ../assets, which in a build is the directory around the unpacked
  # tree, so the project file is put next to it.
  client = buildNpmPackage {
    pname = "mech-client";
    inherit version;
    src = ../frontend;
    # nixpkgs builds npm packages with an older node by default
    nodejs = nodejs_26;
    npmDepsHash = "sha256-VfBzp73I6lRcPcsNX181nfC4o0AaYleLphPtqOOUsxI=";
    postPatch = ''
      cp ${../MechServer.csproj} ../MechServer.csproj
    '';
    installPhase = ''
      runHook preInstall
      mkdir -p $out
      cp -r ../assets/. $out/
      runHook postInstall
    '';
  };

  # The proxy, with the client embedded: `./go.sh build` mirrors assets/ into
  # quic/static/ before `go build` reads it with `go:embed`; here the mirror
  # is the client's output. cgo is off as in `go.sh`, so the result is one
  # static file. The module's tests run in the build.
  proxy = buildGoModule {
    pname = "mech-wt";
    inherit version;
    src = ../quic;
    vendorHash = "sha256-a4vTHsEUP9XiK1ohTPHJuKWjRjlvpPJeYhejZqxUWVg=";
    env.CGO_ENABLED = 0;
    postConfigure = ''
      cp -r "${client}/." static/
    '';
    # `go install` names the binary after the module path's last element
    postInstall = ''
      mv $out/bin/quic $out/bin/mech-wt
    '';
    meta.mainProgram = "mech-wt";
  };

  # The server, framework-dependent: `bin/MechServer` is a wrapper that points
  # DOTNET_ROOT at the ASP.NET Core runtime, which is part of the closure. The
  # project has no third-party NuGet packages; a restore finds the packs it
  # needs among the SDK's own.
  server = buildDotnetModule {
    pname = "mech-server";
    inherit version;
    src = ../.;
    projectFile = "MechServer.csproj";
    executables = [ "MechServer" ];
    dotnet-sdk = dotnet-sdk_10;
    # Kestrel lives in the ASP.NET Core framework, which the SDK's own
    # `runtime` leaves out
    dotnet-runtime = dotnet-sdk_10.aspnetcore;
  };
in
symlinkJoin {
  name = "mech-${version}";
  paths = [
    server
    proxy
  ];
  passthru = {
    inherit client server proxy;
  };
  meta = {
    description = "MECH: the game server and its WebTransport proxy in one closure";
    mainProgram = "mech-wt";
    platforms = server.meta.platforms;
  };
}
