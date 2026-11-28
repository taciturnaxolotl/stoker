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

    logPath = lib.mkOption {
      type = lib.types.str;
      default = "/var/log/stoker-agent.log";
      description = "Path for stoker-agent stdout/stderr logs.";
    };
  };

  config = lib.mkIf cfg.enable {
    launchd.daemons.stoker-agent = {
      serviceConfig = {
        Label = "sh.dunkirk.stoker-agent";
        ProgramArguments = [
          (lib.getExe cfg.package)
          "agent"
          "--config"
          (toString configPath)
        ];
        EnvironmentVariables = {
          PATH = servicePath;
          HOME = "/var/root";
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
