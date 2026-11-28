{ self }:
{ config, lib, pkgs, ... }:

let
  cfg = config.services.stoker-coordinator;
  tomlFormat = pkgs.formats.toml { };
  defaultSettings = {
    state_dir = "/var/lib/stoker-coordinator";
    workdir = "/var/lib/stoker-coordinator/repo";
  };
  mergedSettings = lib.recursiveUpdate defaultSettings cfg.settings;
  generatedConfig = tomlFormat.generate "stoker-coordinator.toml" mergedSettings;
  configPath = if cfg.configFile != null then cfg.configFile else generatedConfig;
  tailscaleEnabled = config.services.tailscale.enable or false;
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
      description = "Open firewallPort on the Tailscale interface only.";
    };

    firewallPort = lib.mkOption {
      type = lib.types.port;
      default = cfg.settings.listen_port or 7420;
      description = "TCP port to open on tailscaleInterface (override if using configFile or custom listen_addr).";
    };

    tailscaleInterface = lib.mkOption {
      type = lib.types.str;
      default = config.services.tailscale.interfaceName or "tailscale0";
      description = "Tailscale network interface name for firewall rules.";
    };

    extraPackages = lib.mkOption {
      type = lib.types.listOf lib.types.package;
      default = [ ];
      description = "Extra packages added to the coordinator service PATH.";
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.str;
      default = null;
      description = "Optional runtime path to an EnvironmentFile for git credentials or tokens (not copied to /nix/store).";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users.${cfg.user} = lib.mkIf (cfg.user == "stoker") {
      isSystemUser = true;
      group = cfg.group;
      home = "/var/lib/stoker-coordinator";
      createHome = true;
    };

    users.groups.${cfg.group} = lib.mkIf (cfg.group == "stoker") { };

    networking.firewall.interfaces.${cfg.tailscaleInterface}.allowedTCPPorts =
      lib.mkIf cfg.openFirewallOnTailscale [ cfg.firewallPort ];

    systemd.services.stoker-coordinator = {
      description = "Stoker deployment coordinator";
      after = [ "network-online.target" ] ++ lib.optional tailscaleEnabled "tailscaled.service";
      wants = [ "network-online.target" ] ++ lib.optional tailscaleEnabled "tailscaled.service";
      wantedBy = [ "multi-user.target" ];
      # Never let switch-to-configuration kill the coordinator mid-deploy;
      # it watches its own unit symlink and exits cleanly once deploys finish.
      restartIfChanged = false;

      path =
        lib.optional (config.nix.enable && config.nix.package != null) config.nix.package
        ++ [
          pkgs.git
          pkgs.openssh
        ]
        ++ cfg.extraPackages;

      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        StateDirectory = "stoker-coordinator";
        CacheDirectory = "stoker-coordinator";
        WorkingDirectory = "/var/lib/stoker-coordinator";
        Environment = [
          "HOME=/var/lib/stoker-coordinator"
          "XDG_CACHE_HOME=/var/cache/stoker-coordinator"
          "STOKER_RESTART_WATCH_FILE=/etc/systemd/system/stoker-coordinator.service"
        ];
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) cfg.environmentFile;
        ExecStart = "${lib.getExe cfg.package} coordinator --config ${lib.escapeShellArg (toString configPath)}";
        Restart = "always";
        RestartSec = "1s";
      };
    };
  };
}
