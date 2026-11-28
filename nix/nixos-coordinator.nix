{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.stoker-coordinator;
  tomlFormat = pkgs.formats.toml { };
  generatedConfig = tomlFormat.generate "stoker-coordinator.toml" cfg.settings;
  configPath = if cfg.configFile != null then cfg.configFile else generatedConfig;
  listenPort = cfg.settings.listen_port or 7420;
in
{
  options.services.stoker-coordinator = {
    enable = lib.mkEnableOption "stoker deployment coordinator";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.stoker;
      description = "The stoker package to run.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "stoker";
      description = "User account under which stoker-coordinator runs.";
    };

    group = lib.mkOption {
      type = lib.types.str;
      default = "stoker";
      description = "Group under which stoker-coordinator runs.";
    };

    configFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional path to a pre-written coordinator.toml (overrides settings).";
    };

    settings = lib.mkOption {
      type = tomlFormat.type;
      default = { };
      description = "Configuration written to coordinator.toml.";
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
      description = "Extra packages added to the coordinator service PATH.";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional EnvironmentFile for git credentials or tokens.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users.${cfg.user} = lib.mkIf (cfg.user == "stoker") {
      isSystemUser = true;
      group = cfg.group;
      home = "/var/lib/stoker";
      createHome = true;
    };

    users.groups.${cfg.group} = lib.mkIf (cfg.group == "stoker") { };

    networking.firewall.interfaces.${cfg.tailscaleInterface}.allowedTCPPorts =
      lib.mkIf cfg.openFirewallOnTailscale [ listenPort ];

    systemd.services.stoker-coordinator = {
      description = "Stoker deployment coordinator";
      after = [ "network-online.target" "tailscaled.service" ];
      wants = [ "network-online.target" "tailscaled.service" ];
      wantedBy = [ "multi-user.target" ];

      path = [
        config.nix.package
        pkgs.git
        pkgs.openssh
      ] ++ cfg.extraPackages;

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        StateDirectory = "stoker";
        CacheDirectory = "stoker";
        WorkingDirectory = "/var/lib/stoker";
        Environment = [
          "HOME=/var/lib/stoker"
          "XDG_CACHE_HOME=/var/cache/stoker"
        ];
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        ExecStart = "${lib.getExe cfg.package} coordinator --config ${configPath}";
        Restart = "on-failure";
        RestartSec = "5s";
      };
    };
  };
}
