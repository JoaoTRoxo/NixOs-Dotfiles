{ lib, buildGoModule }:

buildGoModule {
  pname = "jrxd-offload";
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

  meta = {
    description = "Stream completed jrxd UTC capture days to Google Drive with MD5 verification and pruning";
    mainProgram = "jrxd-offload";
    platforms = lib.platforms.linux;
  };
}
