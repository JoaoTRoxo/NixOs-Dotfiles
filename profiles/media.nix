{ config, lib, pkgs, ... }:

# Native media/torrent stack (migrated off Docker). Every service runs as
# aurea:users so hardlinks between /data/torrents and /data/{movies,series,anime}
# work cleanly, and BindPaths shows them the same /data (and /config where needed)
# layout their existing databases expect.
#
# Web UIs stay off the LAN via the NixOS firewall (reachable over Tailscale, or
# via Caddy/Cloudflare for Seerr); only BitTorrent P2P (6881) is open on the LAN.
let
  migrateDockerBridgeSQLite = db: table: ''
    if [ -f ${db} ]; then
      ${pkgs.sqlite}/bin/sqlite3 ${db} \
        "UPDATE ${table} SET Settings = replace(Settings, '172.17.0.1', '127.0.0.1') WHERE Settings LIKE '%172.17.0.1%';"
    fi
  '';
in
{
  # Empty mount points for BindPaths (merged with profiles/jellyfin.nix)
  systemd.tmpfiles.settings.mediaMountPoints = {
    "/config".d.mode = "0755";
    "/data".d.mode = "0755";
  };

  services.caddy.virtualHosts."http://requests.joaoroxo.com" = {
    extraConfig = ''
      reverse_proxy 127.0.0.1:5055
    '';
  };

  services.cloudflared.tunnels."8d582240-9666-4ad0-ae5d-6215bd6dcad3".ingress."requests.joaoroxo.com" = {
    service = "http://localhost:80";
  };

  # BitTorrent P2P port on the LAN; WebUI (8080) stays Tailscale/localhost only
  networking.firewall = {
    allowedTCPPorts = [ 6881 ];
    allowedUDPPorts = [ 6881 ];
  };

  services.qbittorrent = {
    enable = true;
    user = "aurea";
    group = "users";
    profileDir = "/var/lib/qbittorrent";
    webuiPort = 8080;
    openFirewall = false;
  };
  # The container stored config/BT_backup directly under /var/lib/qbittorrent/qBittorrent
  # via XDG_*=/config rather than --profile's config/ & data/ subdirs.
  systemd.tmpfiles.settings.qbittorrent = lib.mkForce { };
  systemd.services.qbittorrent = {
    environment = {
      XDG_CONFIG_HOME = "/config";
      XDG_DATA_HOME = "/config";
      HOME = "/config";
    };
    serviceConfig = {
      ExecStart = lib.mkForce "${lib.getExe config.services.qbittorrent.package} --webui-port=8080";
      BindPaths = [
        "/var/lib/qbittorrent:/config"
        "/home/aurea/data:/data"
      ];
      ProtectHome = lib.mkForce false;
    };
  };

  services.sonarr = {
    enable = true;
    dataDir = "/var/lib/sonarr";
    user = "aurea";
    group = "users";
  };
  systemd.services.sonarr = {
    # One-time migration from the old Docker bridge IP (docker0 is gone)
    preStart =
      migrateDockerBridgeSQLite "/var/lib/sonarr/sonarr.db" "DownloadClients"
      + migrateDockerBridgeSQLite "/var/lib/sonarr/sonarr.db" "Indexers";
    serviceConfig = {
      BindPaths = [ "/home/aurea/data:/data" ];
      ProtectHome = lib.mkForce false;
    };
  };

  services.radarr = {
    enable = true;
    dataDir = "/var/lib/radarr";
    user = "aurea";
    group = "users";
  };
  systemd.services.radarr.serviceConfig = {
    BindPaths = [ "/home/aurea/data:/data" ];
    ProtectHome = lib.mkForce false;
  };

  services.prowlarr.enable = true;
  systemd.services.prowlarr = {
    preStart = migrateDockerBridgeSQLite "/var/lib/prowlarr/prowlarr.db" "Applications";
    serviceConfig = {
      # Keep existing /var/lib/prowlarr owned by aurea:users instead of DynamicUser's /var/lib/private
      DynamicUser = lib.mkForce false;
      StateDirectory = lib.mkForce "";
      User = "aurea";
      Group = "users";
    };
  };

  services.bazarr = {
    enable = true;
    dataDir = "/var/lib/bazarr";
    user = "aurea";
    group = "users";
  };
  systemd.services.bazarr = {
    preStart = ''
      if [ -f /var/lib/bazarr/config/config.yaml ] && ${pkgs.gnugrep}/bin/grep -q '172\.17\.0\.1' /var/lib/bazarr/config/config.yaml; then
        ${pkgs.gnused}/bin/sed -i 's/172\.17\.0\.1/127.0.0.1/g' /var/lib/bazarr/config/config.yaml
      fi
    '';
    serviceConfig = {
      BindPaths = [
        "/var/lib/bazarr:/config"
        "/home/aurea/data:/data"
      ];
      ProtectHome = lib.mkForce false;
    };
  };

  services.seerr = {
    enable = true;
    port = 5055;
    configDir = "/var/lib/jellyseerr";
  };
  systemd.services.seerr.serviceConfig = {
    # Keep existing /var/lib/jellyseerr (also read via LoadCredential by seerr-telegram,
    # seerr-subtitles and pulse) instead of DynamicUser's /var/lib/private
    DynamicUser = lib.mkForce false;
    StateDirectory = lib.mkForce "";
    User = "aurea";
    Group = "users";
    ReadWritePaths = [ "/var/lib/jellyseerr" ];
  };

  # Needed by Prowlarr for 1337x Cloudflare challenges
  services.flaresolverr = {
    enable = true;
    port = 8191;
  };
  systemd.services.flaresolverr = {
    environment.LOG_LEVEL = "info";
    serviceConfig = {
      # Headless Chromium + SwiftShader can spike all cores on the Q6600
      CPUQuota = "100%";
    };
  };
}
