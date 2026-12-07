{ config, lib, pkgs, ... }:

# Nightly verified offload of completed jrxd UTC days to Google Drive.
# Each completed UTC day is streamed into a single uncompressed tar archive
# (raw captures are already zstd-compressed) so the thousands of daily HIP-4
# outcome directories become one Drive object per day and zero temporary bytes
# are written to the recording disk.
#
# One-time setup: place rclone.conf at /var/lib/jrxd-offload/rclone.conf
# (owned jrxd:jrxd, mode 0600) with a Google Drive remote named "gdrive".
# Dry-run test:
#   sudo systemd-run --wait --pipe -u jrxd-offload-dry \
#     -p User=jrxd -p Group=jrxd -E JRXD_OFFLOAD_DRY_RUN=1 jrxd-offload
let
  dataDir = config.services.jrxd.dataDir;
  remote = "gdrive:jrx/raw";
  retainDays = 3; # keeps today (live) + 2 full UTC days on disk
  bwLimit = "5M"; # keeps uplink headroom so jrxd receive delays stay quiet

  offloadScript = pkgs.writeShellApplication {
    name = "jrxd-offload";
    runtimeInputs = with pkgs; [
      coreutils
      diffutils
      findutils
      gawk
      gnugrep
      gnutar
      rclone
      util-linux
    ];
    text = ''
      set -euo pipefail
      shopt -s nullglob

      data_dir=${lib.escapeShellArg dataDir}
      remote=${lib.escapeShellArg remote}
      retain_days=${toString retainDays}
      bw_limit=${lib.escapeShellArg bwLimit}
      dry_run="''${JRXD_OFFLOAD_DRY_RUN:-0}"
      only_day="''${JRXD_OFFLOAD_ONLY_DAY:-}"

      state_dir="/var/lib/jrxd-offload"
      rclone_cfg="$state_dir/rclone.conf"
      receipts_dir="$state_dir/receipts"

      if [[ ! -r "$rclone_cfg" ]]; then
        echo "jrxd-offload: missing readable rclone config at $rclone_cfg" >&2
        exit 1
      fi
      mkdir -p "$receipts_dir"

      today_utc=$(date -u +%F)
      cutoff_utc=$(date -u -d "$retain_days days ago" +%F)
      echo "jrxd-offload: start (today=$today_utc, prune<=$cutoff_utc, remote=$remote, dry_run=$dry_run)"

      work=$(mktemp -d)
      md5_pid=""
      cleanup() {
        if [[ -n "$md5_pid" ]]; then
          kill "$md5_pid" 2>/dev/null || true
          wait "$md5_pid" 2>/dev/null || true
        fi
        rm -rf "$work"
      }
      trap cleanup EXIT
      mkdir -p "$work/days"

      # Single find pass over the recording disk (depth 4: venue/symbol/stream/YYYY-MM-DD)
      while IFS= read -r -d "" dir; do
        day="''${dir##*/}"
        [[ "$day" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]] || continue
        [[ "$day" < "$today_utc" ]] || continue
        [[ -z "$only_day" || "$day" == "$only_day" ]] || continue
        printf '%s\0' "$dir" >> "$work/days/$day.dirs"
      done < <(find "$data_dir" -mindepth 4 -maxdepth 4 -type d -print0)

      mapfile -t day_lists < <(find "$work/days" -maxdepth 1 -type f -name '*.dirs' | LC_ALL=C sort)

      for df in "''${day_lists[@]}"; do
        day=$(basename "$df" .dirs)
        LC_ALL=C sort -z "$df" > "$work/sorted.dirs"
        : > "$work/day.files"

        incomplete=0
        dir_count=0
        while IFS= read -r -d "" dir; do
          tmp_files=("$dir"/*.tmp)
          if (( ''${#tmp_files[@]} > 0 )); then
            echo "jrxd-offload: skipping $day (temporary file in $dir)"
            incomplete=1
            break
          fi

          for zst in "$dir"/*.jrxraw.zst; do
            if ! flock -s -n "$zst" true; then
              echo "jrxd-offload: skipping $day (locked by jrxd: $zst)"
              incomplete=1
              break 2
            fi
          done

          files=("$dir"/*)
          (( ''${#files[@]} > 0 )) || continue
          dir_count=$((dir_count + 1))

          for f in "''${files[@]}"; do
            [[ -f "$f" ]] || continue
            printf '%s\n' "''${f#"$data_dir"/}" >> "$work/day.files"
          done
        done < "$work/sorted.dirs"

        if (( incomplete != 0 )); then
          continue
        fi
        if [[ ! -s "$work/day.files" ]]; then
          continue
        fi

        LC_ALL=C sort -o "$work/day.files" "$work/day.files"
        file_count=$(wc -l < "$work/day.files")

        remote_tar="$remote/days/''${day}.tar"
        receipt_md5="$receipts_dir/''${day}.md5"
        receipt_files="$receipts_dir/''${day}.files"
        verified=0

        if [[ -f "$receipt_md5" && -f "$receipt_files" ]] && cmp -s "$work/day.files" "$receipt_files"; then
          expected_md5=$(cat "$receipt_md5")
          remote_md5=$(rclone md5sum --config "$rclone_cfg" "$remote_tar" 2>/dev/null | awk '{print $1}' || true)
          if [[ -n "$remote_md5" && "$remote_md5" == "$expected_md5" ]]; then
            verified=1
            echo "jrxd-offload: $day already verified on Drive ($file_count files, md5=$remote_md5)"
          fi
        fi

        if (( verified == 0 )); then
          if [[ "$dry_run" == "1" ]]; then
            action="upload only (inside $retain_days-day buffer)"
            if [[ ! "$day" > "$cutoff_utc" ]]; then
              action="upload, verify MD5, and prune"
            fi
            echo "jrxd-offload: [dry-run] $day: $file_count files across $dir_count dirs -> $remote_tar ($action)"
            continue
          fi

          echo "jrxd-offload: streaming $day ($file_count files across $dir_count dirs) -> $remote_tar"
          fifo="$work/md5.fifo"
          rm -f "$fifo" "$work/local.md5"
          mkfifo "$fifo"

          md5sum < "$fifo" > "$work/local.md5" &
          md5_pid=$!

          tar --sort=name --format=posix --verbatim-files-from \
            -C "$data_dir" -cf - --files-from="$work/day.files" \
            | tee "$fifo" \
            | rclone rcat \
                --config "$rclone_cfg" \
                --drive-chunk-size 64M \
                --low-level-retries 15 \
                --tpslimit 10 \
                --bwlimit "$bw_limit" \
                --stats-one-line \
                --stats 60s \
                "$remote_tar"

          wait "$md5_pid"
          md5_pid=""
          rm -f "$fifo"

          local_md5=$(awk '{print $1}' "$work/local.md5")
          remote_md5=$(rclone md5sum --config "$rclone_cfg" "$remote_tar" | awk '{print $1}')
          if [[ -z "$local_md5" || "$local_md5" != "$remote_md5" ]]; then
            echo "jrxd-offload: MD5 mismatch for $day (local=$local_md5 remote=$remote_md5)" >&2
            exit 1
          fi

          cp "$work/day.files" "$receipt_files.tmp" && mv "$receipt_files.tmp" "$receipt_files"
          printf '%s\n' "$local_md5" > "$receipt_md5.tmp" && mv "$receipt_md5.tmp" "$receipt_md5"
          verified=1
          echo "jrxd-offload: uploaded & verified $day (md5=$local_md5)"
        fi

        if [[ ! "$day" > "$cutoff_utc" ]] && (( verified == 1 )); then
          if [[ "$dry_run" == "1" ]]; then
            echo "jrxd-offload: [dry-run] would prune verified local files for $day ($file_count files)"
            continue
          fi

          still_locked=0
          while IFS= read -r rel; do
            if [[ "$rel" == *.jrxraw.zst ]] && ! flock -s -n "$data_dir/$rel" true; then
              echo "jrxd-offload: aborting prune of $day (became locked: $rel)"
              still_locked=1
              break
            fi
          done < "$work/day.files"

          if (( still_locked == 0 )); then
            while IFS= read -r rel; do
              rm -f -- "$data_dir/$rel"
            done < "$work/day.files"

            while IFS= read -r -d "" dir; do
              rmdir -- "$dir" 2>/dev/null || true
              stream_dir=$(dirname "$dir")
              symbol_dir=$(dirname "$stream_dir")
              if [[ "$(basename "$symbol_dir")" == outcome_* ]]; then
                rmdir -- "$stream_dir" 2>/dev/null || true
                rmdir -- "$symbol_dir" 2>/dev/null || true
              fi
            done < "$work/sorted.dirs"

            echo "jrxd-offload: pruned verified local files for $day ($file_count files)"
          fi
        fi
      done

      echo "jrxd-offload: done"
    '';
  };
in
{
  assertions = [
    {
      assertion = config.services.jrxd.enable;
      message = "profiles/jrxd-offload.nix requires services.jrxd.enable = true.";
    }
  ];

  environment.systemPackages = [
    pkgs.rclone
    offloadScript
  ];

  systemd.services.jrxd-offload = {
    description = "Upload completed jrxd UTC days to Google Drive and prune verified old days";
    wants = [ "network-online.target" ];
    after = [ "network-online.target" ];
    unitConfig.RequiresMountsFor = [ dataDir ];
    serviceConfig = {
      Type = "oneshot";
      ExecStart = lib.getExe offloadScript;
      User = "jrxd";
      Group = "jrxd";
      StateDirectory = "jrxd-offload";
      StateDirectoryMode = "0700";

      # Keep CPU, SATA I/O and uplink gentle while jrxd records live feeds
      Nice = 19;
      CPUSchedulingPolicy = "idle";
      IOSchedulingClass = "idle";

      ReadWritePaths = [ dataDir "/var/lib/jrxd-offload" ];
      ProtectSystem = "strict";
      ProtectHome = true;
      PrivateTmp = true;
      PrivateDevices = true;
      NoNewPrivileges = true;
      CapabilityBoundingSet = "";
      RestrictAddressFamilies = [ "AF_INET" "AF_INET6" "AF_UNIX" ];
      RestrictNamespaces = true;
      RestrictRealtime = true;
      LockPersonality = true;
      MemoryDenyWriteExecute = true;
      ProtectKernelTunables = true;
      ProtectKernelModules = true;
      ProtectControlGroups = true;
      SystemCallArchitectures = "native";
    };
  };

  systemd.timers.jrxd-offload = {
    description = "Run jrxd-offload daily after UTC midnight rollover";
    wantedBy = [ "timers.target" ];
    timerConfig = {
      OnCalendar = "*-*-* 01:15:00 UTC";
      RandomizedDelaySec = "10m";
      Persistent = true;
    };
  };
}
