// Nightly verified offload of completed jrxd UTC days to Google Drive.
//
// Each completed UTC day under DataDir (depth 4: venue/symbol/stream/YYYY-MM-DD)
// is streamed as a single uncompressed PAX tar archive directly into `rclone rcat`
// while computing its MD5 digest in-process (zero temporary bytes written to the
// recording disk). Once verified against Drive's MD5, receipts are written
// atomically, and days at or older than the retention cutoff are pruned after
// re-checking that jrxd holds no flock on any capture file.
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Config holds runtime settings for an offload pass.
type Config struct {
	DataDir    string
	Remote     string
	StateDir   string
	RcloneBin  string
	RetainDays int
	BWLimit    string
	DryRun     bool
	OnlyDay    string

	Now    func() time.Time
	Out    io.Writer
	ErrOut io.Writer
	Rclone RcloneClient
}

// RcloneClient abstracts the two rclone operations needed for offload.
type RcloneClient interface {
	Upload(ctx context.Context, remotePath string, writeFn func(w io.Writer) error) error
	MD5Sum(ctx context.Context, remotePath string) (string, error)
}

type execRclone struct {
	bin        string
	configPath string
	bwLimit    string
	out        io.Writer
	errOut     io.Writer
}

func (r *execRclone) Upload(ctx context.Context, remotePath string, writeFn func(w io.Writer) error) error {
	args := []string{
		"rcat",
		"--config", r.configPath,
		"--drive-chunk-size", "64M",
		"--low-level-retries", "15",
		"--tpslimit", "10",
		"--bwlimit", r.bwLimit,
		"--stats-one-line",
		"--stats", "60s",
		remotePath,
	}
	cmd := exec.CommandContext(ctx, r.bin, args...)
	cmd.Stdout = r.out
	cmd.Stderr = r.errOut

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("rclone rcat stdin pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start rclone rcat: %w", err)
	}

	bw := bufio.NewWriterSize(stdin, 256*1024)
	writeErr := writeFn(bw)
	flushErr := bw.Flush()
	closeErr := stdin.Close()
	waitErr := cmd.Wait()

	if writeErr != nil {
		if waitErr != nil {
			return fmt.Errorf("stream tar to rclone: %w (rclone: %v)", writeErr, waitErr)
		}
		return fmt.Errorf("stream tar to rclone: %w", writeErr)
	}
	if flushErr != nil {
		if waitErr != nil {
			return fmt.Errorf("flush tar to rclone: %w (rclone: %v)", flushErr, waitErr)
		}
		return fmt.Errorf("flush tar to rclone: %w", flushErr)
	}
	if closeErr != nil && waitErr == nil {
		return fmt.Errorf("close rclone stdin: %w", closeErr)
	}
	if waitErr != nil {
		return fmt.Errorf("rclone rcat failed: %w", waitErr)
	}
	return nil
}

func (r *execRclone) MD5Sum(ctx context.Context, remotePath string) (string, error) {
	cmd := exec.CommandContext(ctx, r.bin, "md5sum", "--config", r.configPath, remotePath)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("rclone md5sum %s: %w (%s)", remotePath, err, msg)
		}
		return "", fmt.Errorf("rclone md5sum %s: %w", remotePath, err)
	}
	fields := strings.Fields(stdout.String())
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

func loadConfigFromEnv() (Config, error) {
	retainDays := 3
	if s := os.Getenv("JRXD_OFFLOAD_RETAIN_DAYS"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return Config{}, fmt.Errorf("invalid JRXD_OFFLOAD_RETAIN_DAYS=%q", s)
		}
		retainDays = v
	}

	stateDir := os.Getenv("JRXD_OFFLOAD_STATE_DIR")
	if stateDir == "" {
		stateDir = os.Getenv("STATE_DIRECTORY")
	}
	if stateDir == "" {
		stateDir = "/var/lib/jrxd-offload"
	}

	dataDir := envDefault("JRXD_OFFLOAD_DATA_DIR", "/srv/jrx/raw")
	remote := envDefault("JRXD_OFFLOAD_REMOTE", "gdrive:jrx/raw")
	bwLimit := envDefault("JRXD_OFFLOAD_BW_LIMIT", "5M")
	rcloneBin := envDefault("RCLONE_BIN", "rclone")

	return Config{
		DataDir:    dataDir,
		Remote:     remote,
		StateDir:   stateDir,
		RcloneBin:  rcloneBin,
		RetainDays: retainDays,
		BWLimit:    bwLimit,
		DryRun:     os.Getenv("JRXD_OFFLOAD_DRY_RUN") == "1",
		OnlyDay:    os.Getenv("JRXD_OFFLOAD_ONLY_DAY"),
		Now:        time.Now,
		Out:        os.Stdout,
		ErrOut:     os.Stderr,
	}, nil
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func isDayName(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

// discoverDayDirs walks DataDir to exact depth 4 (venue/symbol/stream/YYYY-MM-DD)
// without scanning deeper, returning directories grouped by day.
func discoverDayDirs(dataDir, todayUTC, onlyDay string) (map[string][]string, error) {
	byDay := make(map[string][]string)

	var walk func(dir string, depth int) error
	walk = func(dir string, depth int) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			name := e.Name()
			full := filepath.Join(dir, name)
			if depth < 4 {
				if err := walk(full, depth+1); err != nil {
					return err
				}
				continue
			}
			if !isDayName(name) {
				continue
			}
			if name >= todayUTC {
				continue
			}
			if onlyDay != "" && name != onlyDay {
				continue
			}
			byDay[name] = append(byDay[name], full)
		}
		return nil
	}

	if err := walk(dataDir, 1); err != nil {
		return nil, err
	}
	for day := range byDay {
		sort.Strings(byDay[day])
	}
	return byDay, nil
}

// isFileLocked checks whether another process holds an exclusive flock on path.
func isFileLocked(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()

	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return true, nil
		}
		return false, err
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false, nil
}

func formatFileList(files []string) []byte {
	var buf bytes.Buffer
	for _, f := range files {
		buf.WriteString(f)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func streamTar(dataDir string, relFiles []string, w io.Writer) error {
	tw := tar.NewWriter(w)
	copyBuf := make([]byte, 128*1024)

	for _, rel := range relFiles {
		full := filepath.Join(dataDir, filepath.FromSlash(rel))
		f, err := os.Open(full)
		if err != nil {
			_ = tw.Close()
			return fmt.Errorf("open %s: %w", rel, err)
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			_ = tw.Close()
			return fmt.Errorf("stat %s: %w", rel, err)
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			_ = f.Close()
			_ = tw.Close()
			return fmt.Errorf("tar header %s: %w", rel, err)
		}
		hdr.Name = rel
		hdr.Format = tar.FormatPAX

		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			_ = tw.Close()
			return fmt.Errorf("write tar header %s: %w", rel, err)
		}
		if _, err := io.CopyBuffer(tw, io.LimitReader(f, fi.Size()), copyBuf); err != nil {
			_ = f.Close()
			_ = tw.Close()
			return fmt.Errorf("write tar body %s: %w", rel, err)
		}
		if err := f.Close(); err != nil {
			_ = tw.Close()
			return fmt.Errorf("close %s: %w", rel, err)
		}
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("finish tar: %w", err)
	}
	return nil
}

func run(ctx context.Context, cfg Config) error {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Out == nil {
		cfg.Out = os.Stdout
	}
	if cfg.ErrOut == nil {
		cfg.ErrOut = os.Stderr
	}

	rcloneCfg := filepath.Join(cfg.StateDir, "rclone.conf")
	receiptsDir := filepath.Join(cfg.StateDir, "receipts")

	if cfg.Rclone == nil {
		f, err := os.Open(rcloneCfg)
		if err != nil {
			return fmt.Errorf("jrxd-offload: missing readable rclone config at %s: %w", rcloneCfg, err)
		}
		_ = f.Close()
		cfg.Rclone = &execRclone{
			bin:        cfg.RcloneBin,
			configPath: rcloneCfg,
			bwLimit:    cfg.BWLimit,
			out:        cfg.Out,
			errOut:     cfg.ErrOut,
		}
	}

	if err := os.MkdirAll(receiptsDir, 0o755); err != nil {
		return fmt.Errorf("create receipts dir: %w", err)
	}

	nowUTC := cfg.Now().UTC()
	todayUTC := nowUTC.Format("2006-01-02")
	cutoffUTC := nowUTC.AddDate(0, 0, -cfg.RetainDays).Format("2006-01-02")
	dryFlag := 0
	if cfg.DryRun {
		dryFlag = 1
	}
	fmt.Fprintf(cfg.Out, "jrxd-offload: start (today=%s, prune<=%s, remote=%s, dry_run=%d)\n",
		todayUTC, cutoffUTC, cfg.Remote, dryFlag)

	byDay, err := discoverDayDirs(cfg.DataDir, todayUTC, cfg.OnlyDay)
	if err != nil {
		return fmt.Errorf("discover day dirs: %w", err)
	}

	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)

	for _, day := range days {
		dirs := byDay[day]
		var files []string
		dirCount := 0
		incomplete := false

		for _, dir := range dirs {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return fmt.Errorf("read dir %s: %w", dir, err)
			}
			var dirFiles []string
			for _, e := range entries {
				name := e.Name()
				full := filepath.Join(dir, name)
				if strings.HasSuffix(name, ".tmp") {
					fmt.Fprintf(cfg.Out, "jrxd-offload: skipping %s (temporary file in %s)\n", day, dir)
					incomplete = true
					break
				}
				if strings.HasSuffix(name, ".jrxraw.zst") {
					locked, err := isFileLocked(full)
					if err != nil {
						return fmt.Errorf("check flock %s: %w", full, err)
					}
					if locked {
						fmt.Fprintf(cfg.Out, "jrxd-offload: skipping %s (locked by jrxd: %s)\n", day, full)
						incomplete = true
						break
					}
				}
				info, err := os.Stat(full)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return fmt.Errorf("stat %s: %w", full, err)
				}
				if !info.Mode().IsRegular() {
					continue
				}
				rel, err := filepath.Rel(cfg.DataDir, full)
				if err != nil {
					return fmt.Errorf("rel path %s: %w", full, err)
				}
				dirFiles = append(dirFiles, filepath.ToSlash(rel))
			}
			if incomplete {
				break
			}
			if len(dirFiles) > 0 {
				dirCount++
				files = append(files, dirFiles...)
			}
		}

		if incomplete || len(files) == 0 {
			continue
		}

		sort.Strings(files)
		fileListBytes := formatFileList(files)

		remoteTar := strings.TrimRight(cfg.Remote, "/") + "/days/" + day + ".tar"
		receiptMD5 := filepath.Join(receiptsDir, day+".md5")
		receiptFiles := filepath.Join(receiptsDir, day+".files")

		verified := false
		if savedFiles, err1 := os.ReadFile(receiptFiles); err1 == nil {
			if savedMD5, err2 := os.ReadFile(receiptMD5); err2 == nil && bytes.Equal(fileListBytes, savedFiles) {
				expectedMD5 := strings.TrimSpace(string(savedMD5))
				remoteMD5, _ := cfg.Rclone.MD5Sum(ctx, remoteTar)
				if remoteMD5 != "" && remoteMD5 == expectedMD5 {
					verified = true
					fmt.Fprintf(cfg.Out, "jrxd-offload: %s already verified on Drive (%d files, md5=%s)\n",
						day, len(files), remoteMD5)
				}
			}
		}

		if !verified {
			if cfg.DryRun {
				action := fmt.Sprintf("upload only (inside %d-day buffer)", cfg.RetainDays)
				if day <= cutoffUTC {
					action = "upload, verify MD5, and prune"
				}
				fmt.Fprintf(cfg.Out, "jrxd-offload: [dry-run] %s: %d files across %d dirs -> %s (%s)\n",
					day, len(files), dirCount, remoteTar, action)
				continue
			}

			fmt.Fprintf(cfg.Out, "jrxd-offload: streaming %s (%d files across %d dirs) -> %s\n",
				day, len(files), dirCount, remoteTar)

			hasher := md5.New()
			err := cfg.Rclone.Upload(ctx, remoteTar, func(w io.Writer) error {
				return streamTar(cfg.DataDir, files, io.MultiWriter(w, hasher))
			})
			if err != nil {
				return fmt.Errorf("upload %s: %w", day, err)
			}

			localMD5 := hex.EncodeToString(hasher.Sum(nil))
			remoteMD5, err := cfg.Rclone.MD5Sum(ctx, remoteTar)
			if err != nil {
				return fmt.Errorf("verify remote md5 for %s: %w", day, err)
			}
			if localMD5 == "" || localMD5 != remoteMD5 {
				return fmt.Errorf("jrxd-offload: MD5 mismatch for %s (local=%s remote=%s)", day, localMD5, remoteMD5)
			}

			if err := writeFileAtomic(receiptFiles, fileListBytes, 0o644); err != nil {
				return fmt.Errorf("write receipt files for %s: %w", day, err)
			}
			if err := writeFileAtomic(receiptMD5, []byte(localMD5+"\n"), 0o644); err != nil {
				return fmt.Errorf("write receipt md5 for %s: %w", day, err)
			}
			verified = true
			fmt.Fprintf(cfg.Out, "jrxd-offload: uploaded & verified %s (md5=%s)\n", day, localMD5)
		}

		if day <= cutoffUTC && verified {
			if cfg.DryRun {
				fmt.Fprintf(cfg.Out, "jrxd-offload: [dry-run] would prune verified local files for %s (%d files)\n",
					day, len(files))
				continue
			}

			stillLocked := false
			for _, rel := range files {
				if !strings.HasSuffix(rel, ".jrxraw.zst") {
					continue
				}
				full := filepath.Join(cfg.DataDir, filepath.FromSlash(rel))
				locked, err := isFileLocked(full)
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return fmt.Errorf("re-check flock %s: %w", rel, err)
				}
				if locked {
					fmt.Fprintf(cfg.Out, "jrxd-offload: aborting prune of %s (became locked: %s)\n", day, rel)
					stillLocked = true
					break
				}
			}

			if !stillLocked {
				for _, rel := range files {
					full := filepath.Join(cfg.DataDir, filepath.FromSlash(rel))
					if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
						return fmt.Errorf("remove %s: %w", rel, err)
					}
				}
				for _, dir := range dirs {
					_ = os.Remove(dir)
					streamDir := filepath.Dir(dir)
					symbolDir := filepath.Dir(streamDir)
					if strings.HasPrefix(filepath.Base(symbolDir), "outcome_") {
						_ = os.Remove(streamDir)
						_ = os.Remove(symbolDir)
					}
				}
				fmt.Fprintf(cfg.Out, "jrxd-offload: pruned verified local files for %s (%d files)\n", day, len(files))
			}
		}
	}

	fmt.Fprintln(cfg.Out, "jrxd-offload: done")
	return nil
}

func main() {
	cfg, err := loadConfigFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := run(context.Background(), cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
