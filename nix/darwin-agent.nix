{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.stoker-agent;
  tomlFormat = pkgs.formats.toml { };
  defaultSettings = {
    platform = "darwin";
    state_dir = "/var/run/stoker";
  };
  mergedSettings = lib.recursiveUpdate defaultSettings cfg.settings;
  generatedConfig = tomlFormat.generate "stoker-agent.toml" mergedSettings;
  configPath = if cfg.configFile != null then cfg.configFile else generatedConfig;

  # Compatible with both standard nix-darwin (nix.enable = true) and Determinate Nix (nix.enable = false).
  extraBinPath = lib.makeBinPath ([ pkgs.git pkgs.openssh ] ++ cfg.extraPackages);
  servicePath = "${extraBinPath}:/run/current-system/sw/bin:/nix/var/nix/profiles/default/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin";

  startWrapper = pkgs.writeShellScript "stoker-agent-start" ''
    set -euo pipefail
    # A secrets manager may still be decrypting it at boot.
    for _ in $(seq 30); do
      if [ -z "''${STOKER_ENV_FILE:-}" ] || [ -r "$STOKER_ENV_FILE" ]; then break; fi
      sleep 1
    done
    if [ -n "''${STOKER_ENV_FILE:-}" ] && [ -r "$STOKER_ENV_FILE" ]; then
      set -a
      # shellcheck disable=SC1090
      . "$STOKER_ENV_FILE"
      set +a
    fi
    exec ${lib.escapeShellArg (lib.getExe cfg.package)} agent --config ${lib.escapeShellArg (toString configPath)}
  '';
in
{
  options.services.stoker-agent = {
    enable = lib.mkEnableOption "stoker deployment agent";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.stoker;
      description = "The stoker package to run.";
    };

    configFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional path to a pre-written agent.toml (overrides settings).";
    };

    settings = lib.mkOption {
      type = tomlFormat.type;
      default = { };
      description = "Configuration written to agent.toml.";
    };

    extraPackages = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      description = "Extra packages added to the agent PATH (e.g. attic-client, cachix).";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Optional runtime path to a KEY=VALUE env file sourced before exec (e.g. for ATTIC_TOKEN / CACHIX_AUTH_TOKEN).";
    };

    logPath = lib.mkOption {
      type = lib.types.str;
      default = "/var/log/stoker-agent.log";
      description = "Path for stoker-agent stdout/stderr logs.";
    };
  };

  config = lib.mkIf cfg.enable {
    system.activationScripts.postActivation.text = lib.mkAfter ''
      /usr/libexec/ApplicationFirewall/socketfilterfw --add ${lib.escapeShellArg (lib.getExe cfg.package)} >/dev/null 2>&1 || true
      /usr/libexec/ApplicationFirewall/socketfilterfw --unblockapp ${lib.escapeShellArg (lib.getExe cfg.package)} >/dev/null 2>&1 || true
    '';

    launchd.daemons.stoker-agent = {
      # Through `command`, which waits for the Nix volume to mount. At boot launchd gets here first, and it never
      # retries a program it couldn't find.
      command =
        if cfg.environmentFile != null then
          toString startWrapper
        else
          lib.escapeShellArgs [
            (lib.getExe cfg.package)
            "agent"
            "--config"
            (toString configPath)
          ];
      serviceConfig = {
        Label = "sh.dunkirk.stoker-agent";
        EnvironmentVariables =
          {
            PATH = servicePath;
            HOME = "/var/root";
          }
          // lib.optionalAttrs (cfg.environmentFile != null) {
            STOKER_ENV_FILE = cfg.environmentFile;
          };
        RunAtLoad = true;
        KeepAlive = true;
        # Critical: allow detached activator/watchdog children to survive
        # when a deploy upgrades and restarts stoker-agent itself.
        AbandonProcessGroup = true;
        StandardOutPath = cfg.logPath;
        StandardErrorPath = cfg.logPath;
      };
    };
  };
}
