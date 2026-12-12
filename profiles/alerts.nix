{ config, lib, pkgs, ... }:

# Telegram alerts (@AureaServerBot) for the kind of thing that failed silently
# before: the calendar sync was broken for 6 weeks, a 5-day outage went
# unnoticed and the containers restart-looped ~25k times. A problem is reported
# once when it starts and once when it clears; if Telegram can't be reached,
# it's retried on the next run.
#
# The binary is pkgs/server-alerts/ (Go, stdlib-only, x86-64-v1 safe, also
# symlinked as telegram-notify); tests: (cd pkgs/server-alerts && go test -v -race ./...)
let
  alerts = pkgs.callPackage ../pkgs/server-alerts/package.nix { };

  # Disks to watch, as name=device. By id, because /dev/sdX names move when a
  # disk is added: on 2026-10-28 the second disk took sda.
  disks = lib.concatStringsSep "," (lib.mapAttrsToList (name: device: "${name}=${device}") {
    system = "/dev/disk/by-id/ata-SAMSUNG_HD103SJ_S246J9EB918624";
    recordings = "/dev/disk/by-id/ata-SAMSUNG_HD501LJ_S0MUJ1MP911549";
  });

  commonEnv = {
    ALERTS_DISKS = disks;
    ALERTS_MOUNTS = "/,/srv/jrx";
    ALERTS_BACKUP_COMPLETE = "/var/backup/aurea/.complete";
    ALERTS_BACKUP_KEY = config.alerts.backupKey;
    TELEGRAM_SECRET_FILE = config.age.secrets.telegram-alerts.path;
    GOMAXPROCS = "1";
    GOGC = "25";
    GOMEMLIMIT = "12MiB";
  };
in
{
  options.alerts.backupKey = lib.mkOption {
    type = lib.types.str;
    description = "Public key the laptop pulls backups with (to check it still does).";
  };

  config = {
    age.secrets.telegram-alerts.file = ../secrets/telegram-alerts.age;

    # Provides both `server-alerts` and the `telegram-notify` symlink
    environment.systemPackages = [ alerts ];

    systemd.services.server-alerts = {
      description = "Check for problems and report them on Telegram";
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      path = [ pkgs.systemd pkgs.smartmontools ];
      environment = commonEnv;
      serviceConfig = {
        Type = "oneshot";
        ExecStart = "${lib.getExe alerts} check";
        StateDirectory = "server-alerts";
        MemoryMax = "32M";
      };
    };
    systemd.timers.server-alerts = {
      wantedBy = [ "timers.target" ];
      timerConfig = {
        OnBootSec = "3m";
        OnUnitActiveSec = "5m";
      };
    };

    # Say when it boots, and whether the previous boot ended cleanly
    systemd.services.server-alerts-boot = {
      description = "Report the boot on Telegram";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ];
      wants = [ "network-online.target" ];
      path = [ pkgs.systemd ];
      environment = commonEnv;
      serviceConfig = {
        Type = "oneshot";
        ExecStart = "${lib.getExe alerts} boot";
        StateDirectory = "server-alerts";
        MemoryMax = "32M";
        # Telegram is unreachable when the boot happens during a network outage
        # (2026-12-11); keep trying instead of failing once and staying silent
        Restart = "on-failure";
        RestartSec = "60s";
      };
      unitConfig.StartLimitIntervalSec = 0;
    };

    # Weekly all-clear: if these stop arriving, the alerts themselves are broken
    systemd.services.server-alerts-weekly = {
      description = "Weekly status on Telegram";
      path = [ pkgs.systemd pkgs.smartmontools ];
      environment = commonEnv;
      serviceConfig = {
        Type = "oneshot";
        ExecStart = "${lib.getExe alerts} weekly";
        StateDirectory = "server-alerts";
        MemoryMax = "32M";
      };
    };
    systemd.timers.server-alerts-weekly = {
      wantedBy = [ "timers.target" ];
      timerConfig = {
        OnCalendar = "Sun 11:00";
        Persistent = true;
      };
    };
  };
}
