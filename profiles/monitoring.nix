{ pkgs, ... }:

# Host metrics for Pulse (profiles/pulse.nix) and SMART monitoring.
# Grafana was removed (Pulse covers the daily dashboard); Prometheus stays for
# now because Pulse queries PromQL for its 24 h charts, disk growth and SMART
# health, tuned down to 60 s scrapes and 3 d retention to keep RAM and HDD
# writes lean.
{
  # The disks are ~2009 Samsung HDDs (the system drive logged SATA CRC errors on
  # 2026-10-20): smartd logs SMART problems to the journal, and the exporter
  # feeds attributes to Prometheus for Pulse.
  services.smartd.enable = true;
  environment.systemPackages = [ pkgs.smartmontools ];

  services.prometheus = {
    enable = true;
    port = 9090;
    retentionTime = "3d";
    globalConfig.scrape_interval = "60s";
    exporters.node = {
      enable = true;
      listenAddress = "127.0.0.1";
      port = 9100;
    };
    exporters.smartctl = {
      enable = true;
      listenAddress = "127.0.0.1";
      port = 9633;
      maxInterval = "5m";
    };
    scrapeConfigs = [
      {
        job_name = "aurea";
        static_configs = [{ targets = [ "127.0.0.1:9100" ]; }];
      }
      {
        job_name = "smartctl";
        scrape_interval = "5m";
        static_configs = [{ targets = [ "127.0.0.1:9633" ]; }];
      }
    ];
  };
}
