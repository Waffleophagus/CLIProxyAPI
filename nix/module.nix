# NixOS module: services.waffleproxy — systemd service for the Waffleophagus
# fork of CLIProxyAPI.
#
# The namespace is `waffleproxy` (not `cliproxyapi`) on purpose: nixpkgs
# >= 26.11 ships its own `services.cliproxyapi` module for the upstream
# release, and re-declaring that namespace collides with "option already
# declared". A distinct namespace lets the two coexist — run the leaner fork,
# the upstream service, or both.
#
# Modeled on the upstream module (nixos/modules/services/misc/cliproxyapi.nix),
# so the option shape and hardening carry over. Declarative settings are
# rendered to YAML; `._secret = "/path"` entries are substituted from
# credential files at service start.
flake:
{
  config,
  lib,
  pkgs,
  utils,
  ...
}:
let
  cfg = config.services.waffleproxy;
  format = pkgs.formats.yaml { };
  stateDir = "/var/lib/waffleproxy";
  configPath = "${stateDir}/config.yaml";

  # Effective (canonical) values, honouring both the v8 nested layout and the
  # legacy flat keys the fork still reads (config_v8.go buildV8Paths).
  # The app gives the canonical (v8 nested) field precedence in partially
  # migrated configs, so an explicit `server.port` / `oauth.auth-dir` must win
  # over a legacy flat key, not the other way round.
  serverPort = if (cfg.settings ? "server" && cfg.settings.server ? "port")
    then cfg.settings.server.port
    else (cfg.settings.port or 8317);
  authDir = if (cfg.settings ? "oauth" && cfg.settings.oauth ? "auth-dir")
    then cfg.settings.oauth.auth-dir
    else (cfg.settings."auth-dir" or stateDir);
  tailscaleEnabled = cfg.settings.tailscale.enabled or false;

  # Render the canonical (v8) layout so the fork reads port/auth-dir from
  # their nested locations regardless of which form the user supplied.
  # Legacy flat keys are stripped from the rendered document (the app maps
  # them onto the v8 paths itself, so keeping both is redundant).
  finalSettings =
    lib.recursiveUpdate
      (lib.removeAttrs cfg.settings [ "port" "auth-dir" ])
      {
        server.port = serverPort;
        oauth.auth-dir = authDir;
      };

  secretsReplacement = utils.genJqSecretsReplacement {
    loadCredential = true;
  } finalSettings configPath;
in
{
  options.services.waffleproxy = {
    enable = lib.mkEnableOption "CLIProxyAPI (Waffleophagus fork)";

    package = lib.mkOption {
      type = lib.types.package;
      # The Svelte-UI build is the default; the UI-less build remains
      # available as an explicit override
      # (`cliproxyapi.packages.<system>.cliproxyapi`).
      default = flake.packages.${pkgs.system}.cliproxyapi-with-ui;
      defaultText = lib.literalMD "cliproxyapi.packages.${pkgs.system}.cliproxyapi-with-ui";
      description = "Package providing the `cliproxyapi` binary.";
    };

    settings = lib.mkOption {
      type = format.type;
      default = { };
      example = lib.literalExpression ''
        {
          server = { port = 8317; };
          oauth = { auth-dir = "/var/lib/waffleproxy"; };
        }
      '';
      description = ''
        CLIProxyAPI YAML configuration. Secret values can be
        specified by `._secret = "/path/to/file"` entries, which
        are substituted at service start. See
        `config.example.yaml` for available options.
      '';
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr lib.types.path;
      default = null;
      description = "Optional environment file for the service.";
    };

    openFirewall = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Open the API port in the NixOS firewall.";
    };

    user = lib.mkOption {
      type = lib.types.str;
      default = "waffleproxy";
      description = "User running the service.";
    };
    group = lib.mkOption {
      type = lib.types.str;
      default = "waffleproxy";
      description = "Group running the service.";
    };
  };

  config = lib.mkIf cfg.enable {
    users.users = lib.mkIf (cfg.user == "waffleproxy") {
      waffleproxy = {
        isSystemUser = true;
        group = cfg.group;
        home = stateDir;
        description = "CLIProxyAPI (Waffleophagus fork) service user";
      };
    };

    users.groups = lib.mkIf (cfg.group == "waffleproxy") {
      waffleproxy = { };
    };

    systemd.services.waffleproxy = {
      description = "CLIProxyAPI (Waffleophagus fork) — OpenAI/Gemini/Claude/Codex/Grok compatible API interfaces";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      wantedBy = [ "multi-user.target" ];
      # LoadCredential only stages the credential files; the generated script
      # is what actually renders config.yaml into StateDirectory before the
      # first ExecStart.
      preStart = secretsReplacement.script;
      serviceConfig = {
        Type = "simple";
        User = cfg.user;
        Group = cfg.group;
        StateDirectory = "waffleproxy";
        StateDirectoryMode = "0700";
        WorkingDirectory = stateDir;
        ExecStart = "${lib.getExe cfg.package} -config ${configPath}";
        Restart = "on-failure";
        RestartSec = 5;
        LoadCredential = secretsReplacement.credentials;
        EnvironmentFile = lib.mkIf (cfg.environmentFile != null) [ cfg.environmentFile ];

        # The OAuth credential directory must stay writable at runtime.
        # (ProtectSystem=strict would otherwise make it read-only.)
        ReadWritePaths = [ authDir ];

        CapabilityBoundingSet = "";
        NoNewPrivileges = true;
        PrivateDevices = true;
        ProtectClock = true;
        ProtectHome = true;
        ProtectKernelModules = true;
        ProtectKernelTunables = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectProc = "invisible";
        ProcSubset = "pid";
        ProtectSystem = "strict";
        ProtectHostname = true;
        ProtectEnvironment = true;
        PrivateUsers = true;
        PrivateTmp = true;
        PrivateIPC = true;
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        # Tailscale's userspace networking (TUN) needs AF_NETLINK; keep the
        # restriction tight when it is not configured.
        RestrictAddressFamilies =
          if tailscaleEnabled
          then [ "AF_INET" "AF_INET6" "AF_NETLINK" ]
          else [ "AF_INET" "AF_INET6" ];
        SystemCallFilter = [ "@system-service" "~@privileged" "~@resources" ];
        SystemCallArchitectures = "native";
        LockPersonality = true;
        MemoryLockStrict = true;
        MemoryDenyWriteExecute = true;
        UMask = "0077";
      };
    };

    networking.firewall.allowedTCPPorts = lib.optional cfg.openFirewall serverPort;
  };
}
