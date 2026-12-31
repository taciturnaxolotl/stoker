<p align="center">
    <img src="https://l4.dunkirk.sh/i/v0wSyTricnBD.svg" alt="stoker title graphic" />
</p>

Stoker is a deploy system for nix that runs deploys on each host keeping a eval cache so that remote evals (from ci or wherever else) are much faster than usual. It is split up into a coordinator service, agent service, and local cli and has rollback similar to [deploy-rs](https://github.com/serokell/deploy-rs) magic rollback.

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
stoker diff --rev some-branch   # needs diff_branches to allow it
stoker diff --uncommitted       # this git or jj checkout; needs allow_uncommitted_diff and write access
stoker deploy
stoker deploy --node edge-vps --rev main
stoker rollback edge-vps
stoker history --limit 10
```

### Without the coordinator

Agents fetch, evaluate, and build on their own, so a deploy does not need the coordinator to be up. `--direct` drives the agents straight from the CLI, and `--fallback-direct` does that only when the coordinator cannot be reached:

```bash
stoker deploy --fallback-direct --rev "$SHA" \
  --nodes-file nodes.json --repo-url https://example.com/fleet.git --push-cache
```

The agents must allow the caller to write (`auth.allowed_tags`, say `tag:deploy`). With no evaluator on the caller, a direct deploy decides "unchanged" after the agent builds, cannot `--dry-run`, always offloads `light` nodes to their `builder_fallback`, and is not recorded in `stoker history`.

### In GitHub Actions

`stoker deploy` writes a job summary with each host's package changes, slow builds, and errors. With `--github-deployments` it also records each changed host as a GitHub deployment, in an environment named after the host. The job needs `deployments: write` and `GITHUB_TOKEN` in the step's environment; if GitHub refuses, stoker warns and the deploy carries on.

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
