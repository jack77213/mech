{
  description = "MECH: a browser mech shooter - C# server, WebGL2 client";

  # One input, pinned in `flake.lock`. Every tool the repo's wrappers run comes
  # from here, so a machine needs nix and nothing else:
  #
  #   ./nix.sh build .#dotnet --no-link        one tool, by attribute
  #   ./nix.sh develop                         a shell with all of them
  #   ./nix.sh build .#mech --no-link         the game: MechServer and mech-wt in one closure
  #
  # The wrappers (`dotnet.sh`, `npm.sh`, `run_tests.sh`, `dev.sh`) resolve the
  # one attribute they need, so `npm.sh` never builds the SDK.
  inputs.nixpkgs.url = "https://channels.nixos.org/nixos-unstable/nixexprs.tar.zst";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      each = f: nixpkgs.lib.genAttrs systems (s: f nixpkgs.legacyPackages.${s});

      tools = {
        # the server (`MechServer.csproj` targets net10.0) and its test console
        dotnet = pkgs: pkgs.dotnet-sdk_10;
        # the client build (webpack) and `node --test`
        node = pkgs: pkgs.nodejs_26;
        # the WebTransport proxy in `quic/` (docs/plans/webtransport-proxy.md)
        go = pkgs: pkgs.go;
        # npm.sh's build sandbox
        bwrap = pkgs: pkgs.bubblewrap;
      };
    in
    {
      packages = each (pkgs:
        (nixpkgs.lib.mapAttrs (_: tool: tool pkgs) tools)
        // {
          # nix/mech.nix builds the game with the wrappers' tools (`buildGoModule` carries `pkgs.go`)
          mech = pkgs.callPackage ./nix/mech.nix {
            dotnet-sdk_10 = tools.dotnet pkgs;
            nodejs_26 = tools.node pkgs;
          };
        });

      devShells = each (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            dotnet-sdk_10 nodejs_26 go bubblewrap git
          ];
        };
      });

      formatter = each (pkgs: pkgs.nixpkgs-fmt);
    };
}
