{ config, inputs, pkgs, ... }:

# jrxd, JRX's recorder of public market data (ADR-033 in JoaoTRoxo/jrx), writes
# raw capture files to the second disk. To update it: nix flake update jrx, nix
# flake archive, nixos-rebuild build, then nixos-rebuild switch, whose
# jrxd-handover-check moves the recorder to the new version with no gap. Build
# first: a build and a handover at once starve the recorders, and the venue then
# resets the standby's connections (2026-11-23, 8 s lost on Hyperliquid).
# `jrxd list /srv/jrx/raw <YYYY-MM-DD>` shows a day's files and gaps
let
  dataDir = "/srv/jrx/raw";
  hyperliquidStreams = [ "trades" "bbo" "l2Book" "l2Book-fast" "activeAssetCtx" ];
  # HIP-3 markets, the perps builders deploy on Hyperliquid: the top 20 by 24 h
  # volume on 2026-10-29 (83% of HIP-3 volume). A fixed list, so each market's
  # history stays unbroken: add markets as they matter, drop only delisted ones
  hip3Markets = [
    "xyz:SKHX" "xyz:GOOGL" "xyz:XYZ100" "xyz:CL" "xyz:SP500"
    "xyz:MU" "xyz:SOXL" "xyz:SKHY" "xyz:SNDK" "xyz:SILVER"
    "xyz:DRAM" "xyz:BRENTOIL" "xyz:MSFT" "xyz:SPCX" "xyz:SMSN"
    "xyz:INTC" "xyz:META" "xyz:NVDA" "xyz:MRVL" "xyz:AMD"
  ];
  # Lean 3-stream set (bbo + trades + activeAssetCtx) for extra Growth-Mode HIP-3
  # markets: everything jrx-lab sim needs at 3 HL subscription slots per market.
  hip3LeanStreams = [ "trades" "bbo" "activeAssetCtx" ];
  hip3ExtraMarkets = [
    "xyz:KORU" "xyz:EWY" "xyz:KIOXIA" "xyz:CXMT" "xyz:SOXS"
    "xyz:NATGAS" "xyz:EUR" "xyz:TSLA" "xyz:ANT" "xyz:AAPL" "xyz:CRWV"
  ];
  binanceTradfiStreams = [ "trade" "bookTicker" ];
  # Deep 24/7 Binance USD-M TradFi leaders paired 1-to-1 with HIP-3 markets above.
  # Trade + bookTicker only (skipping depth@100ms) keeps connections and disk lean.
  binanceTradfiMarkets = [
    "BZUSDT" "CLUSDT" "SOXLUSDT" "NVDAUSDT" "MUUSDT"
    "SKHYNIXUSDT" "SAMSUNGUSDT" "XAGUSDT" "QQQUSDT" "SPYUSDT"
    "NATGASUSDT" "TSLAUSDT" "SOXSUSDT" "CRWVUSDT" "AAPLUSDT"
  ];
in
{
  imports = [ "${inputs.jrx}/packaging/nix/jrxd-service.nix" ];

  # Keep the jrx source out of garbage collection: sudo nixos-rebuild evaluates
  # as root, which has no GitHub key and can't fetch the private repo again
  system.extraDependencies = [ inputs.jrx ];

  # The recording disk, SAMSUNG HD501LJ S0MUJ1MP911549, formatted 2026-10-29.
  # nofail: aurea still boots without it, and jrxd then just doesn't start
  fileSystems."/srv/jrx" = {
    device = "/dev/disk/by-uuid/bdd59dfb-e5e9-41c5-8c34-3f8a3460535d";
    fsType = "ext4";
    options = [ "nofail" "noatime" ];
  };

  # A Binance API key with no permissions: it unlocks public SBE market data only
  age.secrets.jrxd-binance-key.file = ../secrets/jrxd-binance-key.age;

  services.jrxd = {
    enable = true;
    # 1. nixpkgs' cargo-setup-hook exports ZSTD_SYS_USE_PKG_CONFIG=1 and
    #    LIBSQLITE3_SYS_USE_PKG_CONFIG=1, so jrxd links system zstd and sqlite.
    # 2. chacha20 0.10.1's SSE2 backend calls SSE4.1 _mm_extract_epi32, which
    #    LLVM 23 (rustc 1.99.1) emits as `extractps` -> SIGILL on the Q6600.
    #    Force chacha20's pure-Rust soft backend.
    # 3. Disable fat LTO on the Q6600 to keep rebuilds reasonable.
    package = (pkgs.callPackage "${inputs.jrx}/packaging/nix/jrxd.nix" { }).overrideAttrs (old: {
      nativeBuildInputs = (old.nativeBuildInputs or [ ]) ++ [ pkgs.pkg-config ];
      buildInputs = (old.buildInputs or [ ]) ++ [ pkgs.zstd pkgs.sqlite ];
      RUSTFLAGS = ''--cfg chacha20_backend="soft"'';
      CARGO_PROFILE_RELEASE_LTO = "false";
      CARGO_PROFILE_RELEASE_CODEGEN_UNITS = "4";
    });
    inherit dataDir;
    binanceApiKeyFile = config.age.secrets.jrxd-binance-key.path;
    # Hyperliquid instruments of a stream share one connection (jrx #201)
    settings.instruments = [
      { id = "hyperliquid-mainnet:BTC"; streams = hyperliquidStreams; }
      { id = "binance-spot:BTCUSDT"; streams = [ "trade" "bookTicker" "bestBidAsk-sbe" "depth-sbe" ]; }
      { id = "binance-usdm:BTCUSDT"; streams = [ "trade" "bookTicker" "depth@100ms" "markPrice@1s" "forceOrder" "openInterest" ]; }
    ]
      ++ map (market: { id = "hyperliquid-mainnet:${market}"; streams = hyperliquidStreams; }) hip3Markets
      ++ map (market: { id = "hyperliquid-mainnet:${market}"; streams = hip3LeanStreams; }) hip3ExtraMarkets
      ++ map (market: { id = "binance-usdm:${market}"; streams = binanceTradfiStreams; }) binanceTradfiMarkets;
    # HIP-4 contracts that settle on the price of a Hyperliquid instrument above,
    # as Hyperliquid lists them (jrx #236). They ride those instruments'
    # connections, so each stream here must be one they record. Use l2Book-fast
    # rather than bbo: Hyperliquid's HIP-4 bbo omits mirrored No-side orders,
    # whereas l2Book and l2Book-fast merge both sides into the Yes book
    settings.hyperliquid_outcomes.streams = [ "trades" "l2Book-fast" "l2Book" "activeAssetCtx" ];
  };

  # jrxd list and print on the command line, and the recordings readable by
  # the aurea user without sudo (dataDir is 0750 jrxd:jrxd)
  environment.systemPackages = [ config.services.jrxd.package ];
  users.users.aurea.extraGroups = [ "jrxd" ];

  # Receive times are only as good as the clock. Unlike timesyncd, chrony tells
  # the kernel how far off the clock may be, and jrxd records that. chrony
  # clears the kernel's unsynchronised flag only with rtcsync, which conflicts
  # with the module's RTC trimming; without it every jrxd clock record says
  # synced: false (jrx #197)
  services.chrony = {
    enable = true;
    enableRTCTrimming = false;
    extraConfig = "rtcsync";
  };
}
