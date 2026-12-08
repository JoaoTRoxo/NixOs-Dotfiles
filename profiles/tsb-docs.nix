{ config, lib, pkgs, ... }:

# Técnico Solar Boat SE Documentation (tsb-docs)
# Native Go 1.27 static binary (GOAMD64=v1 Core 2 safe) with embedded React SPA
# served at https://se.docs.tecnicosolarboat.com via dedicated TSB Cloudflare Tunnel.
let
  knownHosts = pkgs.writeText "tsb-docs-known-hosts" "gitlab.rnl.tecnico.ulisboa.pt ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMGaP0hqVNDA7CPiPC4zd75JKaNpR2kefJ7qmVEiPtCK\n";
in
{
  users.users.tsb-docs = {
    isSystemUser = true;
    group = "tsb-docs";
    home = "/var/lib/tsb-docs";
  };
  users.groups.tsb-docs = {};

  age.secrets.tsb-docs-tunnel-token = {
    file = ../secrets/tsb-docs-tunnel-token.age;
    mode = "0400";
  };

  age.secrets.tsb-docs-deploy-key = {
    file = ../secrets/tsb-docs-deploy-key.age;
    owner = "tsb-docs";
    group = "tsb-docs";
    mode = "0400";
  };

  age.secrets.tsb-docs-webhook-token = {
    file = ../secrets/tsb-docs-webhook-token.age;
    owner = "tsb-docs";
    group = "tsb-docs";
    mode = "0400";
  };

  age.secrets.tsb-docs-oauth-secret = {
    file = ../secrets/tsb-docs-oauth-secret.age;
    owner = "tsb-docs";
    group = "tsb-docs";
    mode = "0400";
  };

  systemd.tmpfiles.rules = [
    "d /var/lib/tsb-docs 0750 tsb-docs tsb-docs -"
    "d /var/lib/tsb-docs/bin 0755 root root -"
    "d /var/lib/tsb-docs/data 0750 tsb-docs tsb-docs -"
  ];

  systemd.services.tsb-docs = {
    description = "Técnico Solar Boat SE Documentation Server";
    wantedBy = [ "multi-user.target" ];
    after = [ "network-online.target" ];
    wants = [ "network-online.target" ];
    path = [ pkgs.git pkgs.openssh ];
    environment = {
      HOST = "127.0.0.1";
      PORT = "8787";
      PUBLIC_ORIGIN = "https://se.docs.tecnicosolarboat.com";
      DATA_DIR = "/var/lib/tsb-docs/data";
      LOG_LEVEL = "info";

      GIT_REMOTE_URL = "git@gitlab.rnl.tecnico.ulisboa.pt:tecnicosb/se/docsse.git";
      GIT_BRANCH = "dev";
      GITLAB_WEB_URL = "https://gitlab.rnl.tecnico.ulisboa.pt/tecnicosb/se/docsse";
      GIT_COMMITTER_NAME = "TSB Docs";
      GIT_COMMITTER_EMAIL = "docs-bot@tecnicosolarboat.com";
      GIT_SSH_KEY_FILE = config.age.secrets.tsb-docs-deploy-key.path;
      GIT_KNOWN_HOSTS_FILE = "${knownHosts}";
      GITLAB_WEBHOOK_TOKEN_FILE = config.age.secrets.tsb-docs-webhook-token.path;

      SITE_DEV_URL = "https://dev.tsb-docs-se.pages.dev";
      SITE_PROD_URL = "https://se.docs.tecnicosolarboat.com";

      AUTH_MODE = "gitlab";
      GITLAB_OAUTH_BASE_URL = "https://gitlab.rnl.tecnico.ulisboa.pt";
      GITLAB_OAUTH_CLIENT_ID = "dcfdf92b3fbd4a8b1dc6a8f8b6f32ca946757bbba9b4c64f485c17541e5ad21e";
      GITLAB_OAUTH_CLIENT_SECRET_FILE = config.age.secrets.tsb-docs-oauth-secret.path;
      GITLAB_REQUIRED_PROJECT = "tecnicosb/se/docsse";
      SESSION_TTL_HOURS = "2160";
      ADMIN_EMAILS = "joao.roxo@tecnico.ulisboa.pt,matthaus.wany@tecnico.ulisboa.pt";

      PUSH_DEBOUNCE_MS = "10000";
      PUSH_MAX_DELAY_MS = "60000";
      POLL_INTERVAL_MS = "300000";
      CONFLICT_CREATE_MR = "true";
      GOMEMLIMIT = "400MiB";
    };
    serviceConfig = {
      User = "tsb-docs";
      Group = "tsb-docs";
      ExecStart = "/var/lib/tsb-docs/bin/tsb-docs";
      Restart = "always";
      RestartSec = 5;
      TimeoutStopSec = 30;
      MemoryMax = "512M";

      # Hardening
      NoNewPrivileges = true;
      PrivateTmp = true;
      ProtectSystem = "strict";
      ProtectHome = true;
      ReadWritePaths = [ "/var/lib/tsb-docs/data" ];
      ProtectKernelTunables = true;
      ProtectKernelModules = true;
      ProtectControlGroups = true;
      RestrictNamespaces = true;
      LockPersonality = true;
      RestrictAddressFamilies = [ "AF_INET" "AF_INET6" "AF_UNIX" ];
      SystemCallArchitectures = "native";
    };
  };

  systemd.services.cloudflared-tsb-docs = {
    description = "Cloudflare Tunnel for Técnico Solar Boat SE Docs";
    wantedBy = [ "multi-user.target" ];
    after = [ "network-online.target" "tsb-docs.service" ];
    wants = [ "network-online.target" ];
    serviceConfig = {
      ExecStart = "${pkgs.cloudflared}/bin/cloudflared tunnel --no-autoupdate --edge-ip-version auto run --token-file %d/tunnel-token";
      LoadCredential = [
        "tunnel-token:${config.age.secrets.tsb-docs-tunnel-token.path}"
      ];
      DynamicUser = true;
      Restart = "always";
      RestartSec = 5;
      MemoryMax = "128M";

      # Hardening
      NoNewPrivileges = true;
      PrivateTmp = true;
      ProtectSystem = "strict";
      ProtectHome = true;
      ProtectKernelTunables = true;
      ProtectKernelModules = true;
      ProtectControlGroups = true;
      RestrictNamespaces = true;
      LockPersonality = true;
      RestrictAddressFamilies = [ "AF_INET" "AF_INET6" ];
      SystemCallArchitectures = "native";
    };
  };
}
