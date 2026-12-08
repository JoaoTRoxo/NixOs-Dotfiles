{ ... }:

# Native CouchDB 3 for Obsidian LiveSync (migrated off Docker).
# The existing admin hash, UUID and CORS settings live in
# /var/lib/obsidian-couchdb/local.d/docker.ini.
{
  services.couchdb = {
    enable = true;
    bindAddress = "127.0.0.1";
    port = 5984;
    databaseDir = "/var/lib/obsidian-couchdb/data";
    viewIndexDir = "/var/lib/obsidian-couchdb/data";
    extraConfigFiles = [ "/var/lib/obsidian-couchdb/local.d/docker.ini" ];
    configFile = "/var/lib/obsidian-couchdb/local.d/local.ini";
  };

  # Container data was owned by 5984:5984; hand it to the native couchdb user.
  systemd.tmpfiles.rules = [
    "Z /var/lib/obsidian-couchdb - couchdb couchdb - -"
  ];

  services.caddy.virtualHosts."http://sync.joaoroxo.com" = {
    extraConfig = ''
      reverse_proxy 127.0.0.1:5984
    '';
  };

  services.cloudflared.tunnels."8d582240-9666-4ad0-ae5d-6215bd6dcad3".ingress."sync.joaoroxo.com" = {
    service = "http://localhost:80";
  };
}
