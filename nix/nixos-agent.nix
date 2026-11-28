{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.stoker-agent;
  tomlFormat = pkgs.formats.toml { };
  defaultSettings = {
    platform = "nixos";
  };
  mergedSettings = lib.recursiveUpdate defaultSettings cfg.settings;
  generatedConfig = tomlFormat.generate "stoker-agent.toml" mergedSettings;
  configPath = if cfg.configFile != null then cfg.configFile else generatedConfig;
  listenPort = mergedSettings.listen_port or 7421;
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

    openFirewallOnTailscale = lib.mkOption {
      type = lib.types.bool;
      default = true;
      description = "Open listen_port on the Tailscale interface only.";
    };

    tailscaleInterface = lib.mkOption {
      type = lib.types.str;
      default = "tailscale0";
      description = "Tailscale network interface name for firewall rules.";
    };

    extraPackages = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      description = "Extra packages added to the agent service PATH (e.g. attic-client, cachix).";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional EnvironmentFile for cache credentials or git tokens.";
    };
  };

  config = lib.mkIf cfg.enable {
    networking.firewall.interfaces.${cfg.tailscaleInterface}.allowedTCPPorts =
      lib.mkIf cfg.openFirewallOnTailscale [ listenPort ];

    systemd.services.stoker-agent = {
      description = "Stoker deployment agent";
      after = [ "network-online.target" "tailscaled.service" ];
      wants = [ "network-online.target" "tailscaled.service" ];
      wantedBy = [ "multi-user.target" ];

      path = [
        config.nix.package
        pkgs.git
        pkgs.openssh
        pkgs.systemd
      ] ++ cfg.extraPackages;

      serviceConfig = {
        Type = "simple";
        # Root is required for nix-env system profile updates and switch-to-configuration.
        User = "root";
        RuntimeDirectory = "stoker";
        RuntimeDirectoryPreserve = "yes";
        StateDirectory = "stoker";
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        ExecStart = "${lib.getExe cfg.package} agent --config ${configPath}";
        Restart = "on-failure";
        RestartSec = "5s";
      };
    };
  };
}
