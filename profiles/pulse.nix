{ config, lib, inputs, ... }:

# Pulse, the daily dashboard: http://100.124.208.1:8484 on the tailnet (the
# firewall keeps it off the LAN, and it isn't behind the Cloudflare tunnel).
# It shows how aurea, its services and jobs, jrxd's recordings, the media
# stack, the calendar and the projects on GitHub are doing, what needs
# attention, and a morning brief written by Claude. The code is in
# JoaoTRoxo/pulse (the server, the laptop agent and Pulse Desktop); this is
# its configuration. To update it: nix flake update pulse, then rebuild.
#
# The laptop reports its git repos and GitHub (pulse's
# packaging/install-agent.sh sets it up), and writes the brief with Claude
# Code while aurea has no API key.
#
# Optional secrets, used as soon as their file exists (agenix -e <name>):
#   pulse-anthropic.age  a Claude API key: aurea writes the brief itself,
#                        and the page can answer questions
#   pulse-github.age     a GitHub token (read access): GitHub without the
#                        laptop
#   pulse-jellyfin.age   a Jellyfin API key: who's watching what
#   pulse-fenix.age      IST FenixEdu OAuth2 app credentials (FENIX_CLIENT_ID,
#                        FENIX_CLIENT_SECRET, FENIX_REDIRECT_URI)
#   pulse-telegram-uni.age
#                        Telegram bot for uni deadline reminders and commands
#                        (TELEGRAM_BOT_TOKEN, TELEGRAM_CHAT_ID)
let
  port = 8484;
  tailscaleIp = "100.124.208.1";

  optionalSecrets = lib.filterAttrs (_: file: builtins.pathExists file) {
    anthropic = ../secrets/pulse-anthropic.age;
    github = ../secrets/pulse-github.age;
    jellyfin = ../secrets/pulse-jellyfin.age;
    fenix = ../secrets/pulse-fenix.age;
    telegram-uni = ../secrets/pulse-telegram-uni.age;
    gemini = ../secrets/pulse-gemini.age;
    uni-imap = ../secrets/pulse-uni-imap.age;
  };

  web = name: url: { inherit name url; };
  tailnet = p: "http://${tailscaleIp}:${toString p}";

  settings = rec {
    name = "João";
    listen = "0.0.0.0:${toString port}";
    # What the page may be opened as (anything else is refused, so another
    # site can't read it by pointing a domain of its own at aurea)
    hosts = [ tailscaleIp "aurea" "localhost" "127.0.0.1" ];
    timezone = config.time.timeZone;
    prometheus = "http://127.0.0.1:${toString config.services.prometheus.port}";
    temperature = ''max(node_hwmon_temp_celsius{chip=~"platform_coretemp.*"})'';
    mounts = [
      { path = "/"; name = "System disk"; }
      { path = "/srv/jrx"; name = "Recordings disk"; }
    ];
    # By id, as in alerts.nix: sdX names move
    disks = {
      system = "/dev/disk/by-id/ata-SAMSUNG_HD103SJ_S246J9EB918624";
      recordings = "/dev/disk/by-id/ata-SAMSUNG_HD501LJ_S0MUJ1MP911549";
    };

    services =
      map (s: s // { group = "Media"; }) [
        (web "Jellyfin" "https://stream.joaoroxo.com" // { unit = "jellyfin.service"; })
        (web "Seerr" "https://requests.joaoroxo.com" // { unit = "seerr.service"; })
        (web "Sonarr" (tailnet 8989) // { unit = "sonarr.service"; })
        (web "Radarr" (tailnet 7878) // { unit = "radarr.service"; })
        (web "Prowlarr" (tailnet 9696) // { unit = "prowlarr.service"; })
        (web "qBittorrent" (tailnet 8080) // { unit = "qbittorrent.service"; })
        (web "Bazarr" (tailnet 6767) // { unit = "bazarr.service"; })
        { name = "FlareSolverr"; unit = "flaresolverr.service"; }
        { name = "Seerr on Telegram"; unit = "seerr-telegram.service"; }
        { name = "Subtitle requests"; unit = "seerr-subtitles.service"; }
      ]
      ++ map (s: s // { group = "Apps"; }) [
        { name = "jrxd recorder"; unit = "jrxd.service"; }
        (web "Treino" (tailnet 8585) // { unit = "treino.service"; })
        { name = "CP Seat Watch"; unit = "cp-seat-watch.service"; }
        (web "Radicale" "https://calendar.joaoroxo.com" // { unit = "radicale.service"; })
        { name = "Obsidian sync"; unit = "couchdb.service"; }
      ]
      ++ map (s: s // { group = "Infrastructure"; }) [
        { name = "Cloudflare tunnel"; unit = "cloudflared-tunnel-8d582240-9666-4ad0-ae5d-6215bd6dcad3.service"; }
        { name = "Caddy"; unit = "caddy.service"; }
        { name = "Tailscale"; unit = "tailscaled.service"; }
        (web "AdGuard Home" (tailnet 3000) // { unit = "adguardhome.service"; })
        (web "Prometheus" (tailnet config.services.prometheus.port) // { unit = "prometheus.service"; })
        { name = "smartd"; unit = "smartd.service"; }
        { name = "chrony"; unit = "chronyd.service"; }
      ];

    # Timers: the last run's result, and a warning when one stops running
    jobs = [
      { unit = "backup-snapshot"; name = "Nightly backup snapshot"; max_age_hours = 36; }
      { unit = "jrxd-offload"; name = "jrxd Drive offload"; max_age_hours = 36; }
      { unit = "server-alerts"; name = "Alert checks"; max_age_hours = 1; }
      { unit = "vdirsyncer-sync"; name = "iCloud calendar sync"; max_age_hours = 1; }
      { unit = "recyclarr"; name = "Recyclarr"; max_age_hours = 36; }
      { unit = "nix-gc"; name = "Nix garbage collection"; max_age_hours = 192; }
      { unit = "fstrim"; name = "fstrim"; max_age_hours = 192; }
    ];

    # What its buttons may restart or run. Not Infrastructure: restarting that
    # could cut off the way in (Tailscale, Caddy, the tunnel), and there's no
    # login on the page.
    manage =
      map (s: s.unit) (lib.filter (s: s.group != "Infrastructure") services)
      ++ map (j: "${j.unit}.service") jobs;

    # Through Cloudflare and Caddy, as anyone outside sees them
    endpoints = [
      (web "stream.joaoroxo.com" "https://stream.joaoroxo.com/health")
      (web "requests.joaoroxo.com" "https://requests.joaoroxo.com/")
      (web "calendar.joaoroxo.com" "https://calendar.joaoroxo.com/")
      (web "sync.joaoroxo.com" "https://sync.joaoroxo.com/")
    ];

    jrxd = { dir = config.services.jrxd.dataDir; unit = "jrxd.service"; };
    sonarr = { url = "http://127.0.0.1:8989"; };
    radarr = { url = "http://127.0.0.1:7878"; };
    seerr = { url = "http://127.0.0.1:5055"; public_url = "https://requests.joaoroxo.com"; };
    jellyfin = { url = "http://127.0.0.1:8096"; public_url = "https://stream.joaoroxo.com"; };
    # Radicale's copy of the iCloud calendars (vdirsyncer-bridge.nix), read
    # as the bridge's user
    calendar = {
      url = "http://127.0.0.1:5232/roxo/";
      user = "roxo";
      calendars = {
        home.label = "Home";
        work.label = "Work";
        app-tecnico-classes.label = "Classes";
        app-tecnico-evaluations = { label = "Evaluations"; kind = "evaluation"; };
      };
    };
    uni = {
      redirect_uri = "http://${tailscaleIp}:${toString port}/api/uni/callback";
      radicale_calendar = "uni-deadlines";
      ical_feeds = [ ];
      imap = {
        host = "mail.tecnico.ulisboa.pt";
        port = 993;
        folder = "INBOX";
        lookback_days = 21;
        max_messages = 90;
        max_extract_per_run = 6;
      };
      gemini = {
        model = "gemini-3.1-flash-lite";
        chat_model = "gemini-3.8-flash";
      };
      telegram = {
        notify_hours = [ 48 24 6 ];
        digest_hour = 8;
      };
      train_api = "http://127.0.0.1:8491";
    };
    aurea_tools = {
      treino_url = "http://${tailscaleIp}:8585";
      seerr_url = "http://127.0.0.1:5055";
      seerr_credential = "seerr-settings";
    };
    ai = { model = "claude-opus-5-5"; effort = "medium"; brief_after = 6; };
  };
in
{
  imports = [ "${inputs.pulse}/packaging/nix/pulse-service.nix" ];

  # Keep pulse's source out of garbage collection, as jrx's: root can't
  # fetch the private repo again
  system.extraDependencies = [ inputs.pulse ];

  age.secrets = lib.mapAttrs' (name: file:
    lib.nameValuePair "pulse-${name}" { inherit file; }) optionalSecrets;

  services.pulse = {
    enable = true;
    inherit settings;
    credentials = {
      sonarr = config.age.secrets.sonarr-api-key.path;
      radarr = config.age.secrets.radarr-api-key.path;
      seerr-settings = "/var/lib/jellyseerr/settings.json";
      radicale = config.age.secrets.radicale-bridge-pass.path;
    } // lib.mapAttrs (name: _: config.age.secrets."pulse-${name}".path) optionalSecrets;
    # jrxd list; and jrxd's recordings are 0750 jrxd:jrxd
    path = [ config.services.jrxd.package ];
    supplementaryGroups = [ "jrxd" ];
  };
}
