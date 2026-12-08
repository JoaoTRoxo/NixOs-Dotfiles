{ config, lib, pkgs, ... }:

# Nightly verified offload of completed jrxd UTC days to Google Drive.
# Each completed UTC day is streamed into a single uncompressed PAX tar archive
# (raw captures are already zstd-compressed) so the thousands of daily HIP-4
# outcome directories become one Drive object per day and zero temporary bytes
# are written to the recording disk.
#
# The worker is pkgs/jrxd-offload/ (Go, stdlib-only, x86-64-v1 safe);
# tests: (cd pkgs/jrxd-offload && go test -v -race ./...)
#
# One-time setup: place rclone.conf at /var/lib/jrxd-offload/rclone.conf
# (owned jrxd:jrxd, mode 0600) with a Google Drive remote named "gdrive".
# Dry-run test:
#   sudo systemd-run --wait --pipe -u jrxd-offload-dry \
#     -p User=jrxd -p Group=jrxd -E JRXD_OFFLOAD_DRY_RUN=1 jrxd-offload
let
  dataDir = config.services.jrxd.dataDir;
  offload = pkgs.callPackage ../pkgs/jrxd-offload/package.nix { };
in
{
  assertions = [
    {
      assertion = config.services.jrxd.enable;
      message = "profiles/jrxd-offload.nix requires services.jrxd.enable = true.";
    }
  ];

  environment.systemPackages = [
    pkgs.rclone
    offload
  ];

  systemd.services.jrxd-offload = {
    description = "Upload completed jrxd UTC days to Google Drive and prune verified old days";
    wants = [ "network-online.target" ];
    after = [ "network-online.target" ];
    unitConfig.RequiresMountsFor = [ dataDir ];
    environment = {
      JRXD_OFFLOAD_DATA_DIR = dataDir;
      JRXD_OFFLOAD_REMOTE = "gdrive:jrx/raw";
      JRXD_OFFLOAD_RETAIN_DAYS = "3"; # keeps today (live) + 2 full UTC days on disk
      JRXD_OFFLOAD_BW_LIMIT = "5M";   # keeps uplink headroom so jrxd receive delays stay quiet
      JRXD_OFFLOAD_STATE_DIR = "/var/lib/jrxd-offload";
      RCLONE_BIN = lib.getExe pkgs.rclone;
      GOMAXPROCS = "1";
      GOGC = "25";
      GOMEMLIMIT = "32MiB";
    };
    serviceConfig = {
      Type = "oneshot";
      ExecStart = lib.getExe offload;
      User = "jrxd";
      Group = "jrxd";
      StateDirectory = "jrxd-offload";
      StateDirectoryMode = "0700";

      # Keep CPU, SATA I/O and uplink gentle while jrxd records live feeds
      Nice = 19;
      CPUSchedulingPolicy = "idle";
      IOSchedulingClass = "idle";

      ReadWritePaths = [ dataDir "/var/lib/jrxd-offload" ];
      ProtectSystem = "strict";
      ProtectHome = true;
      PrivateTmp = true;
      PrivateDevices = true;
      NoNewPrivileges = true;
      CapabilityBoundingSet = "";
      RestrictAddressFamilies = [ "AF_INET" "AF_INET6" "AF_UNIX" ];
      RestrictNamespaces = true;
      RestrictRealtime = true;
      LockPersonality = true;
      MemoryDenyWriteExecute = true;
      ProtectKernelTunables = true;
      ProtectKernelModules = true;
      ProtectControlGroups = true;
      SystemCallArchitectures = "native";
    };
  };

  systemd.timers.jrxd-offload = {
    description = "Run jrxd-offload daily after UTC midnight rollover";
    wantedBy = [ "timers.target" ];
    timerConfig = {
      OnCalendar = "*-*-* 01:15:00 UTC";
      RandomizedDelaySec = "10m";
      Persistent = true;
    };
  };
}
