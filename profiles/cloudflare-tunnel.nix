{ config, pkgs, ... }:

{
  users.users.cloudflared = {
    group = "cloudflared";
    isSystemUser = true;
  };
  users.groups.cloudflared = {};

  age.secrets.vault-tunnel = {
    file = ../secrets/vault-tunnel.age;
    owner = "cloudflared";
    group = "cloudflared";
  };

  services.caddy = {
    enable = true;
    # cloudflared connects from localhost and sends the visitor's address in
    # X-Forwarded-For; trust it so Jellyfin & co. see real client IPs instead of 127.0.0.1
    globalConfig = ''
      servers {
        trusted_proxies static 127.0.0.1/32 ::1/128
      }
    '';
  };

  environment.systemPackages = [ pkgs.cloudflared ];

  services.cloudflared = {
    enable = true;
    tunnels."8d582240-9666-4ad0-ae5d-6215bd6dcad3" = {
        credentialsFile = config.age.secrets.vault-tunnel.path;
        # Default is IPv4 only; with auto the tunnel survives losing IPv4 on the LAN (2026-11-03)
        edgeIPVersion = "auto";
        default = "http_status:404";
    };
  };

  # Never give up on the tunnel. After a boot with the LAN link down (2026-12-11,
  # 42 min) cloudflared failed its DNS lookup 6 times in a second, hit systemd's
  # start limit and stayed dead for 23 h, taking every public service with it
  systemd.services."cloudflared-tunnel-8d582240-9666-4ad0-ae5d-6215bd6dcad3" = {
    unitConfig.StartLimitIntervalSec = 0;
    serviceConfig.RestartSec = "10s";
  };
}
