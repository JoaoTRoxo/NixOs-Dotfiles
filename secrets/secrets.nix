let
        roxo = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBvbx6tMWqkVWBiWxZ1WpUn2kT3ZPT+4xUQgNV4K98Gx roxo@archlinux";
	aurea = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKo8x+TC35LMBUvsgK8nkqSO0NnKTiWuZubnCO2UUjJ0 root@zeno";
	hosts = [ aurea roxo ];
in {
    "vault-tunnel.age".publicKeys = [ aurea roxo ];
    "couchdb-secret.age".publicKeys = [ aurea roxo ];
    "radicale-users.age".publicKeys = [ aurea roxo ];
    "icloud-app-pass.age".publicKeys = [ aurea roxo ];
    "radicale-bridge-pass.age".publicKeys = [ aurea roxo ];
    "telegram-alerts.age".publicKeys = [ aurea roxo ];
    "seerr-telegram.age".publicKeys = [ aurea roxo ];
    "cp-seat-watch.age".publicKeys = [ aurea roxo ];
    "sonarr-api-key.age".publicKeys = [ aurea roxo ];
    "radarr-api-key.age".publicKeys = [ aurea roxo ];
    "jrxd-binance-key.age".publicKeys = [ aurea roxo ];
    "pulse-anthropic.age".publicKeys = [ aurea roxo ];
    "pulse-github.age".publicKeys = [ aurea roxo ];
    "pulse-jellyfin.age".publicKeys = [ aurea roxo ];
    "pulse-fenix.age".publicKeys = [ aurea roxo ];
    "pulse-telegram-uni.age".publicKeys = [ aurea roxo ];
    "pulse-gemini.age".publicKeys = [ aurea roxo ];
    "pulse-uni-imap.age".publicKeys = [ aurea roxo ];
    "tsb-docs-tunnel-token.age".publicKeys = [ aurea roxo ];
    "tsb-docs-deploy-key.age".publicKeys = [ aurea roxo ];
    "tsb-docs-webhook-token.age".publicKeys = [ aurea roxo ];
    "tsb-docs-oauth-secret.age".publicKeys = [ aurea roxo ];
    "tsb-docs-oauth-secret-saut.age".publicKeys = [ aurea roxo ];
    }
