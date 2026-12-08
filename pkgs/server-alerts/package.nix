{ lib, buildGoModule }:

buildGoModule {
  pname = "server-alerts";
  version = "0.1.0";

  src = lib.cleanSource ./.;

  # Zero external Go dependencies.
  vendorHash = null;

  env = {
    CGO_ENABLED = "0";
    # Core 2 Quad Q6600 (Kentsfield) is x86-64-v1 only.
    GOAMD64 = "v1";
  };
  ldflags = [ "-s" "-w" ];
  tags = [ "netgo" ];

  postInstall = ''
    ln -s server-alerts $out/bin/telegram-notify
  '';

  meta = {
    description = "System health alerts and Telegram notifier for aurea";
    mainProgram = "server-alerts";
    platforms = lib.platforms.linux;
  };
}
