# NixOS module: the supervisor as a native systemd service (docs/39).
#
# A function of the flake's `self` so `package` defaults to the flake's own
# build: `nixosModules.default = import ./nix/module.nix self;`.
self:
{
  config,
  lib,
  pkgs,
  ...
}:
let
  cfg = config.services.runnero;
  settingsFormat = pkgs.formats.yaml { };

  # Rendered into the world-readable store: never put secrets here (enforced
  # by the assertion below, docs/39 §5.1).
  configFile = settingsFormat.generate "runnero.yaml" cfg.settings;

  stateDir = "/var/lib/runnero";
  localSocket = lib.hasPrefix "unix://" cfg.settings.docker-host;
  privilegedPort = cfg.settings.port < 1024;

  secretKeys = [
    "db-encryption-key"
    "webhook-github-secret"
    "webhook-gitea-secret"
    "webhook-forgejo-secret"
    "tailscale-auth-key"
  ];
  leakedKeys = lib.filter (k: cfg.settings ? ${k}) secretKeys;

  # Runs a CLI subcommand as the service identity, with the same config,
  # data dir and secrets (docs/39 §3.5). PID 1 reads the environment file, so
  # the wrapper never touches the secret itself. The config file goes through
  # SUPERVISOR_CONFIG rather than --config: `import` defines its own local
  # --config flag (the file to import), which shadows the root one.
  #
  # On a terminal the command gets a pty, which takes the unit down with it.
  # With any stream redirected a pty would merge stderr into stdout, so the
  # unit gets the caller's streams instead. It then survives systemd-run, so
  # the wrapper stops it on a signal, and it never gets the terminal as stdin:
  # an orphan reading it would take what is typed at the shell next.
  adminWrapper = pkgs.writeShellApplication {
    name = "runnero-admin";
    runtimeInputs = [
      config.systemd.package
      pkgs.coreutils
    ];
    text = ''
      # For a closed stream, systemd-run would hand the unit one of its own
      # descriptors. Bash may leave this script open on the lowest closed one,
      # which then counts as closed too. Only the link in /proc is tested: its
      # target may refuse root a stat (a FUSE mount without allow_root) while
      # the stream is open. Without a readable /proc, streams count as open.
      closed() {
        [ -x "/proc/$$/fd" ] || return 1
        [ ! -L "/proc/$$/fd/$1" ] || [ "/proc/$$/fd/$1" -ef "$0" ]
      }
      if closed 0; then exec </dev/null; fi
      if closed 1; then exec >/dev/null; fi
      if closed 2; then exec 2>/dev/null; fi

      if [ "$(id -u)" -ne 0 ]; then
        echo "runnero-admin: must be run as root (try: sudo runnero-admin $*)" >&2
        exit 1
      fi
      unit="runnero-admin-$$-$RANDOM.service"
      run=(
        systemd-run --wait --collect --quiet --unit="$unit"
        --uid=runnero --gid=runnero
        -p EnvironmentFile=${cfg.environmentFile}
        -p WorkingDirectory=${stateDir}
        --setenv=SUPERVISOR_CONFIG=${configFile}
      )

      if [ -t 0 ] && [ -t 1 ] && [ -t 2 ]; then
        exec "''${run[@]}" --pty ${lib.getExe cfg.package} "$@"
      fi

      no_input=
      if [ -t 0 ]; then
        exec </dev/null
        no_input=1
      fi

      # Stops until systemd-run has returned: the signal may arrive before
      # the unit exists.
      # shellcheck disable=SC2329 # called by the traps below
      stop() {
        trap "" INT TERM HUP
        while :; do
          systemctl stop "$unit" >/dev/null 2>&1 || true
          kill -0 "''${!:-}" 2>/dev/null || break
          sleep 0.1
        done
        exit "$1"
      }
      trap 'stop 130' INT
      trap 'stop 143' TERM
      trap 'stop 129' HUP

      # In the background, so that bash runs the traps while waiting.
      "''${run[@]}" --pipe ${lib.getExe cfg.package} "$@" <&0 &
      status=0
      wait "$!" || status=$?
      if [ "$status" -ne 0 ] && [ -n "$no_input" ]; then
        echo "runnero-admin: output is redirected, so the command could not read from the terminal." >&2
        echo "If it asked for confirmation, run it without redirection, pipe the answer in (echo y | runnero-admin ...), or pass --yes to import." >&2
      fi
      exit "$status"
    '';
  };
in
{
  options.services.runnero = {
    enable = lib.mkEnableOption "the runnero Actions runner supervisor";

    package = lib.mkOption {
      type = lib.types.package;
      default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      defaultText = lib.literalExpression "runnero.packages.\${system}.default";
      description = "The runnero-supervisor package to run.";
    };

    settings = lib.mkOption {
      default = { };
      description = ''
        Supervisor configuration, rendered to YAML and passed as `--config`.
        Keys are the config-file keys of the daemon (the `envKeys` map in
        `internal/config/config.go`). The rendered file lands in the Nix store:
        secrets belong in {option}`services.runnero.environmentFile`.
      '';
      type = lib.types.submodule {
        freeformType = settingsFormat.type;
        options = {
          port = lib.mkOption {
            type = lib.types.port;
            default = 8090;
            description = "HTTP port for the API and web control interface.";
          };
          log-level = lib.mkOption {
            type = lib.types.enum [
              "debug"
              "info"
              "warn"
              "error"
            ];
            default = "info";
            description = "Log level.";
          };
          docker-host = lib.mkOption {
            type = lib.types.str;
            default = "unix:///run/docker.sock";
            description = ''
              Docker engine endpoint. A `tcp://` value (socket proxy, remote
              engine) skips the local Docker assertion and the `docker` group.
            '';
          };
          shutdown-mode = lib.mkOption {
            type = lib.types.enum [
              "detach"
              "drain"
            ];
            default = "detach";
            description = ''
              What stopping the unit does to runner containers (docs/03 §7).
              `detach` leaves every runner running and registered: the next
              start adopts them, so a restart or a `nixos-rebuild switch`
              never interrupts a job. `drain` deregisters idle runners and
              waits for busy ones (up to the `shutdown_timeout_seconds` app
              setting, default 300s) before force-terminating them: use it
              to take the host out of service.
            '';
          };
          data-dir = lib.mkOption {
            type = lib.types.str;
            default = stateDir;
            readOnly = true;
            description = "Data directory; fixed to the unit's StateDirectory.";
          };
        };
      };
    };

    environmentFile = lib.mkOption {
      type = lib.types.nullOr (
        lib.types.pathWith {
          inStore = false;
          absolute = true;
        }
      );
      default = null;
      example = "/run/secrets/runnero.env";
      description = ''
        Dotenv file loaded into the daemon's environment by systemd (read as
        root). Must carry `SUPERVISOR_DB_ENCRYPTION_KEY` and any other secret
        (webhook secrets, `SUPERVISOR_TAILSCALE_AUTHKEY`). Store paths are
        rejected: a path literal would be copied into the world-readable
        Nix store.
      '';
    };

    openFirewall = lib.mkOption {
      type = lib.types.bool;
      default = false;
      description = "Open {option}`services.runnero.settings.port` on TCP.";
    };
  };

  config = lib.mkIf cfg.enable {
    assertions = [
      {
        assertion = cfg.environmentFile != null;
        message = ''
          services.runnero.environmentFile must be set: the daemon needs
          SUPERVISOR_DB_ENCRYPTION_KEY (at least 32 bytes) from it.
        '';
      }
      {
        assertion = leakedKeys == [ ];
        message = ''
          services.runnero.settings must not contain secrets (found:
          ${lib.concatStringsSep ", " leakedKeys}): the rendered config is
          world-readable in the Nix store. Put them in
          services.runnero.environmentFile as SUPERVISOR_* variables instead.
        '';
      }
      {
        assertion = !localSocket || config.virtualisation.docker.enable;
        message = ''
          services.runnero talks to a local Docker socket
          (settings.docker-host = ${cfg.settings.docker-host}): enable
          virtualisation.docker.enable, or point docker-host at a tcp:// engine.
        '';
      }
    ];

    users.users.runnero = {
      isSystemUser = true;
      group = "runnero";
      home = stateDir;
      description = "runnero supervisor";
    };
    users.groups.runnero = { };

    environment.systemPackages = [ adminWrapper ];

    networking.firewall.allowedTCPPorts = lib.mkIf cfg.openFirewall [ cfg.settings.port ];

    systemd.services.runnero = {
      description = "runnero Actions runner supervisor";
      wantedBy = [ "multi-user.target" ];
      # `wants`, not `requires`: a Docker outage is a handled state (/readyz
      # answers degraded); `requires` would bounce the supervisor on every
      # engine restart.
      wants = [
        "network-online.target"
        "docker.service"
        "docker.socket"
      ];
      after = [
        "network-online.target"
        "docker.service"
        "docker.socket"
      ];

      serviceConfig = {
        ExecStart = "${lib.getExe cfg.package} daemon --config ${configFile}";
        EnvironmentFile = cfg.environmentFile;
        User = "runnero";
        Group = "runnero";
        # Scoped to the service: the runnero user itself is not in `docker`.
        SupplementaryGroups = lib.optional localSocket "docker";

        StateDirectory = "runnero";
        StateDirectoryMode = "0750";
        WorkingDirectory = stateDir;
        UMask = "0027";

        Restart = "on-failure";
        RestartSec = "5s";
        # Detach (the default) bounds its own shutdown at 10s
        # (daemonShutdownTimeout); runner containers live in Docker's cgroups,
        # not this unit's, so stopping the unit never kills them. Drain waits
        # for busy runners up to shutdown_timeout_seconds (default 300s), then
        # up to 30s to stop those still busy and the same 10s: raise this if
        # you raise that setting (docs/39 §3.4).
        TimeoutStopSec = lib.mkDefault (if cfg.settings.shutdown-mode == "drain" then "6min" else "30s");

        AmbientCapabilities = lib.optional privilegedPort "CAP_NET_BIND_SERVICE";
        CapabilityBoundingSet = lib.optional privilegedPort "CAP_NET_BIND_SERVICE";

        # Hardening (docs/39 §3.4). It limits what a compromised daemon can do
        # to the host directly; it cannot limit what it can do through the
        # Docker socket.
        NoNewPrivileges = true;
        ProtectSystem = "strict";
        ProtectHome = true;
        PrivateTmp = true;
        PrivateDevices = true;
        ProtectKernelTunables = true;
        ProtectKernelModules = true;
        ProtectKernelLogs = true;
        ProtectControlGroups = true;
        ProtectClock = true;
        ProtectHostname = true;
        ProtectProc = "invisible";
        RestrictNamespaces = true;
        RestrictRealtime = true;
        RestrictSUIDSGID = true;
        LockPersonality = true;
        MemoryDenyWriteExecute = true;
        SystemCallArchitectures = "native";
        SystemCallFilter = [
          "@system-service"
          "~@privileged"
          "~@resources"
        ];
        # AF_NETLINK: tsnet's network monitor (docs/26).
        RestrictAddressFamilies = [
          "AF_UNIX"
          "AF_INET"
          "AF_INET6"
          "AF_NETLINK"
        ];
      };
    };
  };
}
