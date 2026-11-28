{
  description = "stoker - warm-store deployment orchestrator for NixOS and nix-darwin fleets";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
  };

  outputs = { self, nixpkgs }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
        "x86_64-darwin"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs supportedSystems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      packages = forAllSystems (pkgs:
        let
          stoker = pkgs.buildGoModule {
            pname = "stoker";
            version = self.shortRev or "dev";
            src = self;

            vendorHash = "sha256-wIslRtbS76LdXPTM07R5dxVJoFHUyrcHLyBkDDfoC9c=";

            subPackages = [ "cmd/stoker" ];

            env.CGO_ENABLED = if pkgs.stdenv.hostPlatform.isLinux then 0 else 1;

            ldflags = [
              "-s"
              "-w"
              "-X tangled.org/dunkirk.sh/stoker/internal/cli.Version=${self.shortRev or "dev"}"
            ];

            meta = with pkgs.lib; {
              description = "Warm-store deployment orchestrator for NixOS and nix-darwin fleets";
              homepage = "https://tangled.org/dunkirk.sh/stoker";
              license = licenses.mit;
              mainProgram = "stoker";
            };
          };
        in
        {
          inherit stoker;
          default = stoker;
        });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = with pkgs; [
            go
            gopls
            git
          ];
        };
      });

      nixosModules = {
        coordinator = import ./nix/nixos-coordinator.nix { inherit self; };
        agent = import ./nix/nixos-agent.nix { inherit self; };
      };

      darwinModules = {
        agent = import ./nix/darwin-agent.nix { inherit self; };
      };
    };
}
