{ config, lib, pkgs, ... }:

# Técnico Solar Boat documentation editors (tsb-docs)
# One native Go static binary (GOAMD64=v1, Core 2 safe) with the React SPA embedded,
# run once per docs repo, all behind the dedicated TSB Cloudflare Tunnel:
#   SE    https://se.docs.tecnicosolarboat.com -> 127.0.0.1:8787  (tecnicosb/se/docsse)
#   SAut  https://sa.docs.tecnicosolarboat.com -> 127.0.0.1:8788  (tecnicosb/saut/docssaut)
# The tunnel is remotely managed: each hostname -> port route lives in the TSB
# Cloudflare dashboard, not here. The binary is deployed by hand to /var/lib/tsb-docs/bin.
let
  knownHosts = pkgs.writeText "tsb-docs-known-hosts" "gitlab.rnl.tecnico.ulisboa.pt ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMGaP0hqVNDA7CPiPC4zd75JKaNpR2kefJ7qmVEiPtCK\n";
  secrets = config.age.secrets;

  instances = {
    tsb-docs = {
      description = "Técnico Solar Boat SE Documentation Server";
      port = 8787;
      dataDir = "/var/lib/tsb-docs/data";
      origin = "https://se.docs.tecnicosolarboat.com";
      project = "tecnicosb/se/docsse";
      siteDevUrl = "https://dev.tsb-docs-se.pages.dev";
      admins = [ "joao.roxo@tecnico.ulisboa.pt" "matthaus.wany@tecnico.ulisboa.pt" ];
      oauthClientId = "dcfdf92b3fbd4a8b1dc6a8f8b6f32ca946757bbba9b4c64f485c17541e5ad21e";
      oauthSecret = "tsb-docs-oauth-secret";
    };
    tsb-docs-saut = {
      description = "Técnico Solar Boat SAut Documentation Server";
      port = 8788;
      dataDir = "/var/lib/tsb-docs/saut-data";
      origin = "https://sa.docs.tecnicosolarboat.com";
      project = "tecnicosb/saut/docssaut";
      siteDevUrl = null;
      admins = [ "joao.roxo@tecnico.ulisboa.pt" ];
      oauthClientId = "b6797350507e8aeb1a322a0741b1d581fdaa6902d85d96be256ce70e462789bd";
      oauthSecret = "tsb-docs-oauth-secret-saut";
    };
  };

  mkService = name: i: {
    description = i.description;
    wantedBy = [ "multi-user.target" ];
    after = [ "network-online.target" ];
    wants = [ "network-online.target" ];
    path = [ pkgs.git pkgs.openssh ];
    environment = {
      HOST = "127.0.0.1";
      PORT = toString i.port;
      PUBLIC_ORIGIN = i.origin;
      DATA_DIR = i.dataDir;
      LOG_LEVEL = "info";

      GIT_REMOTE_URL = "git@gitlab.rnl.tecnico.ulisboa.pt:${i.project}.git";
      GIT_BRANCH = "dev";
      GITLAB_WEB_URL = "https://gitlab.rnl.tecnico.ulisboa.pt/${i.project}";
      GIT_COMMITTER_NAME = "TSB Docs";
      GIT_COMMITTER_EMAIL = "docs-bot@tecnicosolarboat.com";
      GIT_SSH_KEY_FILE = secrets.tsb-docs-deploy-key.path;
      GIT_KNOWN_HOSTS_FILE = "${knownHosts}";
      GITLAB_WEBHOOK_TOKEN_FILE = secrets.tsb-docs-webhook-token.path;

      SITE_PROD_URL = i.origin;

      # One GitLab OAuth app per instance; each origin's
      # /api/auth/callback must be listed in that app's redirect URIs.
      AUTH_MODE = "gitlab";
      GITLAB_OAUTH_BASE_URL = "https://gitlab.rnl.tecnico.ulisboa.pt";
      GITLAB_OAUTH_CLIENT_ID = i.oauthClientId;
      GITLAB_OAUTH_CLIENT_SECRET_FILE = secrets.${i.oauthSecret}.path;
      GITLAB_REQUIRED_PROJECT = i.project;
      SESSION_TTL_HOURS = "2160";
      ADMIN_EMAILS = lib.concatStringsSep "," i.admins;

      PUSH_DEBOUNCE_MS = "10000";
      PUSH_MAX_DELAY_MS = "60000";
      POLL_INTERVAL_MS = "300000";
      CONFLICT_CREATE_MR = "true";
      GOMEMLIMIT = "400MiB";
    } // lib.optionalAttrs (i.siteDevUrl != null) {
      SITE_DEV_URL = i.siteDevUrl;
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
      ReadWritePaths = [ i.dataDir ];
      ProtectKernelTunables = true;
      ProtectKernelModules = true;
      ProtectControlGroups = true;
      RestrictNamespaces = true;
      LockPersonality = true;
      RestrictAddressFamilies = [ "AF_INET" "AF_INET6" "AF_UNIX" ];
      SystemCallArchitectures = "native";
    };
  };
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

  age.secrets.tsb-docs-oauth-secret-saut = {
    file = ../secrets/tsb-docs-oauth-secret-saut.age;
    owner = "tsb-docs";
    group = "tsb-docs";
    mode = "0400";
  };

  systemd.tmpfiles.rules = [
    "d /var/lib/tsb-docs 0750 tsb-docs tsb-docs -"
    "d /var/lib/tsb-docs/bin 0755 root root -"
  ] ++ lib.mapAttrsToList (_: i: "d ${i.dataDir} 0750 tsb-docs tsb-docs -") instances;

  systemd.services = lib.mapAttrs mkService instances // {
    cloudflared-tsb-docs = {
      description = "Cloudflare Tunnel for Técnico Solar Boat Docs";
      wantedBy = [ "multi-user.target" ];
      after = [ "network-online.target" ] ++ map (n: "${n}.service") (lib.attrNames instances);
      wants = [ "network-online.target" ];
      serviceConfig = {
        ExecStart = "${pkgs.cloudflared}/bin/cloudflared tunnel --no-autoupdate --edge-ip-version auto run --token-file %d/tunnel-token";
        LoadCredential = [
          "tunnel-token:${secrets.tsb-docs-tunnel-token.path}"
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
  };
}
