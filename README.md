# stoker

Warm-store deployment orchestrator for NixOS and nix-darwin fleets.

`stoker` ships as a single Go binary with three modes:
- **`stoker coordinator`**: keeps a persistent git mirror and warm Nix eval cache, diffs exact toplevel derivations against live hosts, routes builds (local vs. fallback builder), and streams NDJSON deploy progress.
- **`stoker agent`**: root daemon on each NixOS or nix-darwin host exposing a minimal HTTP API for status, local/offloaded builds, detached activation, and watchdog rollback.
- **`stoker` CLI**: triggers deploys, diffs, status checks, rollbacks, and deploy history from any workstation or CI runner.

## Highlights
- **Flexible auth**: Tailscale `LocalClient.WhoIs` (tags, users, MagicDNS nodes/FQDNs) by default, or bearer tokens (`auth.mode = "token"`) for non-Tailscale networks.
- **Exact `.drv` diffing**: evaluates `outPath` + `drvPath` in a single `nix eval` call and skips unchanged hosts in seconds.
- **Smart build routing**: `role = "builder"` builds locally against its warm store; `role = "light"` builds trivial config derivations locally and offloads heavy compiles to a matching `builder_fallback` with synchronous cache push.
- **Crash-safe rollback**: activations run in detached systemd units (NixOS) or detached process groups (nix-darwin) so self-upgrades never kill the switch. An independent watchdog reverts automatically if `/confirm` does not arrive before the deadline. NixOS supports two-stage `test` -> `/confirm` -> `boot`.
- **Flexible fleet inventory**: declare nodes inline in `coordinator.toml` or load them from a JSON/TOML `nodes_file` inside your flake repo.

## Quick Start

See [`examples/coordinator.toml`](examples/coordinator.toml), [`examples/agent.toml`](examples/agent.toml), and [`examples/github-deploy.yaml`](examples/github-deploy.yaml).

### NixOS / nix-darwin Flake Modules

```nix
{
  inputs.stoker.url = "git+https://tangled.org/dunkirk.sh/stoker";

  outputs = { nixpkgs, darwin, stoker, ... }: {
    nixosConfigurations.coordinator = nixpkgs.lib.nixosSystem {
      modules = [
        stoker.nixosModules.coordinator
        stoker.nixosModules.agent
        {
          services.stoker-coordinator = {
            enable = true;
            settings = {
              repo_url = "https://github.com/your-org/your-nix-config.git";
              auth = {
                allowed_tags = [ "tag:deploy" ];
                allowed_users = [ "you@example.com" ];
                allow_all_tailnet_read = true;
              };
              nodes.coordinator = {
                address = "coordinator:7421";
                system = "x86_64-linux";
              };
            };
          };
          services.stoker-agent = {
            enable = true;
            settings.auth.allowed_nodes = [ "coordinator" ];
          };
        }
      ];
    };

    darwinConfigurations.mac = darwin.lib.darwinSystem {
      modules = [
        stoker.darwinModules.agent
        {
          services.stoker-agent = {
            enable = true;
            settings.auth.allowed_nodes = [ "coordinator" ];
          };
        }
      ];
    };
  };
}
```

### CLI Usage

```bash
export STOKER_COORDINATOR=coordinator:7420

stoker status
stoker diff
stoker deploy
stoker deploy --node edge-vps --rev main
stoker rollback edge-vps
stoker history --limit 10
```

The canonical repo for this is hosted on tangled over at [`https://tangled.org/dunkirk.sh/stoker`](https://tangled.org/dunkirk.sh/stoker)

<p align="center">
    <img src="https://raw.githubusercontent.com/taciturnaxolotl/carriage/main/.github/images/line-break.svg" />
</p>

<p align="center">
    <i><code>&copy; 2026-present <a href="https://dunkirk.sh">Kieran Klukas</a></code></i>
</p>

<p align="center">
    <a href="https://tangled.org/dunkirk.sh/stoker/blob/main/LICENSE.md"><img src="https://img.shields.io/static/v1.svg?style=for-the-badge&label=License&message=MIT&logoColor=d9e0ee&colorA=363a4f&colorB=b7bdf8"/></a>
</p>
