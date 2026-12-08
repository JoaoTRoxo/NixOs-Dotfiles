// System health checks, boot/weekly reports, and Telegram notifications for aurea.
//
// Subcommands:
//   server-alerts check          5-minute health & SMART/thermal/backup check
//   server-alerts boot           report boot & whether previous shutdown was clean
//   server-alerts weekly         weekly all-clear summary
//   server-alerts notify <msg>   send a one-off Telegram message (also symlinked as telegram-notify)
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	diskAlertThresholdPct = 90
	cpuHotAlertC          = 85
	cpuHotClearMaxC       = 79
	backupSnapshotMaxAge  = 36 * time.Hour
	backupPullMaxAge      = 5 * 24 * time.Hour
	bootUptimeMaxSec      = 900
	maxTelegramRunes      = 4000
	restartLoopDelta      = 3
)

var kernelDiskErrRe = regexp.MustCompile(`ICRC ABRT|exception Emask|I/O error`)

// DiskSpec pairs a friendly disk name with its /dev/disk/by-id path.
type DiskSpec struct {
	Name   string
	Device string
}

// Config holds paths and thresholds for server-alerts.
type Config struct {
	StateDir       string
	SecretFile     string
	TelegramAPI    string
	Disks          []DiskSpec
	Mounts         []string
	BackupComplete string
	BackupKey      string
	HwmonRoot      string
	ProcUptime     string

	Now      func() time.Time
	Notifier Notifier
	Sys      System
	Out      io.Writer
	ErrOut   io.Writer
}

// State is persisted atomically to <StateDir>/state.json.
type State struct {
	Active         map[string]string `json:"active"`
	Restarts       map[string]int    `json:"restarts"`
	Smart          map[string]int64  `json:"smart"`
	LastRun        int64             `json:"last_run"`
	LastBackupPull int64             `json:"last_backup_pull"`
}

func newState() *State {
	return &State{
		Active:   make(map[string]string),
		Restarts: make(map[string]int),
		Smart:    make(map[string]int64),
	}
}

// Notifier delivers alert messages.
type Notifier interface {
	Send(ctx context.Context, msg string) error
}

// MountUsage reports disk space for a mounted filesystem.
type MountUsage struct {
	Mounted    bool
	UsedPct    int
	AvailBytes uint64
}

// SmartData is the subset of `smartctl -j -H -A` we inspect.
type SmartData struct {
	Passed     *bool
	Attributes []SmartAttr
}

type SmartAttr struct {
	ID       int
	Name     string
	RawValue int64
}

// System abstracts host inspection so checks are cleanly unit-testable.
type System interface {
	FailedUnits(ctx context.Context) ([]string, error)
	UnitLogs(ctx context.Context, unit string, lines int) (string, error)
	ServiceRestarts(ctx context.Context) (map[string]int, error)
	MountUsage(mount string) (MountUsage, error)
	PathExists(path string) bool
	Smart(ctx context.Context, device string) (*SmartData, error)
	KernelDiskErrors(ctx context.Context, sinceUnix int64) (int, error)
	LatestBackupPull(ctx context.Context, fingerprint string, sinceArg string) (int64, error)
	PrevBootClean(ctx context.Context) bool
	WaitForDNS(ctx context.Context, host string) bool
}

// --- Telegram client ---

type telegramNotifier struct {
	apiBase string
	token   string
	chatID  string
	cli     *http.Client
	sleep   func(time.Duration)
}

func loadTelegramNotifier(secretPath, apiBase string) (*telegramNotifier, error) {
	vars, err := parseEnvFile(secretPath)
	if err != nil {
		return nil, fmt.Errorf("read telegram secret %s: %w", secretPath, err)
	}
	token := vars["TELEGRAM_BOT_TOKEN"]
	chatID := vars["TELEGRAM_CHAT_ID"]
	if token == "" || chatID == "" {
		return nil, fmt.Errorf("telegram secret missing TELEGRAM_BOT_TOKEN or TELEGRAM_CHAT_ID")
	}
	if apiBase == "" {
		apiBase = "https://api.telegram.org"
	}
	return &telegramNotifier{
		apiBase: strings.TrimRight(apiBase, "/"),
		token:   token,
		chatID:  chatID,
		cli: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				Proxy:               http.ProxyFromEnvironment,
				MaxIdleConns:        2,
				MaxIdleConnsPerHost: 2,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		},
		sleep: time.Sleep,
	}, nil
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}

func (t *telegramNotifier) Send(ctx context.Context, msg string) error {
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", t.apiBase, t.token)
	form := url.Values{}
	form.Set("chat_id", t.chatID)
	form.Set("text", truncateRunes(msg, maxTelegramRunes))
	encoded := form.Encode()

	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt) * 2 * time.Second
			t.sleep(backoff)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if err != nil {
			// Avoid leaking token from endpoint URL.
			return errors.New("telegram: invalid request")
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := t.cli.Do(req)
		if err != nil {
			// Strip URL containing bot token from url.Error.
			var ue *url.Error
			if errors.As(err, &ue) {
				lastErr = fmt.Errorf("telegram send failed: %v", ue.Err)
			} else {
				lastErr = fmt.Errorf("telegram send failed: %v", err)
			}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		lastErr = fmt.Errorf("telegram HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
			return lastErr
		}
	}
	return lastErr
}

// parseEnvFile parses shell-style KEY=VALUE lines (with optional export prefix and quotes).
func parseEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	out := make(map[string]string)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out, sc.Err()
}

// --- Host System implementation ---

type hostSystem struct{}

func (hostSystem) FailedUnits(ctx context.Context) ([]string, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "list-units", "--state=failed", "--plain", "--no-legend").Output()
	if err != nil {
		return nil, err
	}
	var units []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 0 {
			units = append(units, fields[0])
		}
	}
	return units, sc.Err()
}

func (hostSystem) UnitLogs(ctx context.Context, unit string, lines int) (string, error) {
	out, err := exec.CommandContext(ctx, "journalctl", "-u", unit, "-n", strconv.Itoa(lines), "-o", "cat", "--no-pager").Output()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	sc := bufio.NewScanner(bytes.NewReader(out))
	first := true
	for sc.Scan() {
		if !first {
			b.WriteByte('\n')
		}
		first = false
		b.WriteString(truncateRunes(sc.Text(), 200))
	}
	return b.String(), nil
}

func (hostSystem) ServiceRestarts(ctx context.Context) (map[string]int, error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=Id,NRestarts", "*.service").Output()
	if err != nil {
		return nil, err
	}
	return parseServiceRestarts(out), nil
}

func parseServiceRestarts(raw []byte) map[string]int {
	res := make(map[string]int)
	sc := bufio.NewScanner(bytes.NewReader(raw))
	var id string
	var n int
	hasN := false
	flush := func() {
		if id != "" && hasN {
			res[id] = n
		}
		id = ""
		n = 0
		hasN = false
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Id="):
			id = strings.TrimPrefix(line, "Id=")
		case strings.HasPrefix(line, "NRestarts="):
			if v, err := strconv.Atoi(strings.TrimPrefix(line, "NRestarts=")); err == nil {
				n = v
				hasN = true
			}
		case line == "":
			flush()
		}
	}
	flush()
	return res
}

func (hostSystem) MountUsage(mount string) (MountUsage, error) {
	clean := filepath.Clean(mount)
	var st syscall.Stat_t
	if err := syscall.Stat(clean, &st); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MountUsage{Mounted: false}, nil
		}
		return MountUsage{}, err
	}
	if clean != "/" {
		var parent syscall.Stat_t
		if err := syscall.Stat(filepath.Dir(clean), &parent); err != nil {
			return MountUsage{}, err
		}
		if st.Dev == parent.Dev {
			return MountUsage{Mounted: false}, nil
		}
	}
	var sfs syscall.Statfs_t
	if err := syscall.Statfs(clean, &sfs); err != nil {
		return MountUsage{}, err
	}
	return calcMountUsage(sfs.Blocks, sfs.Bfree, sfs.Bavail, uint64(sfs.Bsize)), nil
}

func calcMountUsage(blocks, bfree, bavail, bsize uint64) MountUsage {
	used := uint64(0)
	if blocks > bfree {
		used = blocks - bfree
	}
	totalAvail := used + bavail
	pct := 0
	if totalAvail > 0 {
		pct = int((used*100 + totalAvail - 1) / totalAvail)
	}
	return MountUsage{
		Mounted:    true,
		UsedPct:    pct,
		AvailBytes: bavail * bsize,
	}
}

func (hostSystem) PathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (hostSystem) Smart(ctx context.Context, device string) (*SmartData, error) {
	// smartctl exits non-zero (bitmask) on disk health warnings while still writing valid JSON.
	out, err := exec.CommandContext(ctx, "smartctl", "-j", "-H", "-A", device).Output()
	if len(out) == 0 && err != nil {
		return nil, err
	}
	return parseSmartJSON(out)
}

func parseSmartJSON(raw []byte) (*SmartData, error) {
	var parsed struct {
		SmartStatus *struct {
			Passed *bool `json:"passed"`
		} `json:"smart_status"`
		AtaSmartAttributes *struct {
			Table []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
				Raw  struct {
					Value int64 `json:"value"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	sd := &SmartData{}
	if parsed.SmartStatus != nil {
		sd.Passed = parsed.SmartStatus.Passed
	}
	if parsed.AtaSmartAttributes != nil {
		for _, a := range parsed.AtaSmartAttributes.Table {
			sd.Attributes = append(sd.Attributes, SmartAttr{
				ID:       a.ID,
				Name:     a.Name,
				RawValue: a.Raw.Value,
			})
		}
	}
	return sd, nil
}

func (hostSystem) KernelDiskErrors(ctx context.Context, sinceUnix int64) (int, error) {
	cmd := exec.CommandContext(ctx, "journalctl", "-k", "-q", "--no-pager", "--since", "@"+strconv.FormatInt(sinceUnix, 10))
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		return 0, nil
	}
	count := 0
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if kernelDiskErrRe.MatchString(sc.Text()) {
			count++
		}
	}
	return count, nil
}

func (hostSystem) LatestBackupPull(ctx context.Context, fingerprint string, sinceArg string) (int64, error) {
	cmd := exec.CommandContext(ctx, "journalctl", "-q", "--no-pager", "-o", "short-unix",
		"--since", sinceArg, "-t", "sshd-session", "-t", "sshd")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	var latest int64
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, fingerprint) {
			continue
		}
		if ts, ok := parseJournalUnixTimestamp(line); ok && ts > latest {
			latest = ts
		}
	}
	_ = cmd.Wait()
	return latest, nil
}

func parseJournalUnixTimestamp(line string) (int64, bool) {
	first, _, _ := strings.Cut(line, " ")
	secStr, _, _ := strings.Cut(first, ".")
	v, err := strconv.ParseInt(secStr, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (hostSystem) PrevBootClean(ctx context.Context) bool {
	out, err := exec.CommandContext(ctx, "journalctl", "-b", "-1", "-n", "30", "-o", "cat", "--no-pager").Output()
	if err != nil {
		return false
	}
	return bytes.Contains(out, []byte("Journal stopped"))
}

func (hostSystem) WaitForDNS(ctx context.Context, host string) bool {
	for i := 0; i < 60; i++ {
		if _, err := net.DefaultResolver.LookupHost(ctx, host); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Second):
		}
	}
	return false
}

// --- Helpers ---

// sshKeyFingerprint computes the OpenSSH "SHA256:<base64>" fingerprint of a public key line.
func sshKeyFingerprint(pubKey string) (string, error) {
	fields := strings.Fields(pubKey)
	if len(fields) < 2 {
		return "", fmt.Errorf("invalid SSH public key")
	}
	blob, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", fmt.Errorf("decode SSH key blob: %w", err)
	}
	sum := sha256.Sum256(blob)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

func readCoretempMaxC(hwmonRoot string) int {
	entries, err := os.ReadDir(hwmonRoot)
	if err != nil {
		return 0
	}
	maxC := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "hwmon") {
			continue
		}
		dir := filepath.Join(hwmonRoot, e.Name())
		nameBytes, err := os.ReadFile(filepath.Join(dir, "name"))
		if err != nil || strings.TrimSpace(string(nameBytes)) != "coretemp" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(dir, "temp*_input"))
		for _, m := range matches {
			b, err := os.ReadFile(m)
			if err != nil {
				continue
			}
			milli, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				continue
			}
			c := milli / 1000
			// On Core 2 (Q6600), hitting TjMax (100°C) can wrap the DTS readout negative.
			if c < 0 {
				c = 100
			}
			if c > maxC {
				maxC = c
			}
		}
	}
	return maxC
}

func readUptimeSeconds(procUptime string) (int64, error) {
	b, err := os.ReadFile(procUptime)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, fmt.Errorf("empty uptime file")
	}
	secStr, _, _ := strings.Cut(fields[0], ".")
	return strconv.ParseInt(secStr, 10, 64)
}

func formatBytesIEC(b uint64) string {
	const (
		kiB = 1024
		miB = 1024 * kiB
		giB = 1024 * miB
		tiB = 1024 * giB
	)
	switch {
	case b >= tiB:
		return fmt.Sprintf("%.1fT", float64(b)/float64(tiB))
	case b >= giB:
		return fmt.Sprintf("%.0fG", float64(b)/float64(giB))
	case b >= miB:
		return fmt.Sprintf("%.0fM", float64(b)/float64(miB))
	case b >= kiB:
		return fmt.Sprintf("%.0fK", float64(b)/float64(kiB))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

func diskFullKey(mount string) string {
	trimmed := strings.TrimRight(mount, "/")
	return "disk-full" + strings.ReplaceAll(trimmed, "/", "-")
}

// --- State persistence + legacy migration ---

func loadState(stateDir string, disks []DiskSpec) (*State, error) {
	statePath := filepath.Join(stateDir, "state.json")
	raw, err := os.ReadFile(statePath)
	if err == nil {
		st := newState()
		if err := json.Unmarshal(raw, st); err != nil {
			return nil, fmt.Errorf("parse %s: %w", statePath, err)
		}
		if st.Active == nil {
			st.Active = make(map[string]string)
		}
		if st.Restarts == nil {
			st.Restarts = make(map[string]int)
		}
		if st.Smart == nil {
			st.Smart = make(map[string]int64)
		}
		return st, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return migrateLegacyState(stateDir, disks), nil
}

// migrateLegacyState imports state from the previous bash script's files so
// upgrading causes zero duplicate alerts or missed resolutions.
func migrateLegacyState(stateDir string, disks []DiskSpec) *State {
	st := newState()

	if entries, err := os.ReadDir(filepath.Join(stateDir, "active")); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(stateDir, "active", e.Name())); err == nil {
				st.Active[e.Name()] = string(b)
			}
		}
	}

	if entries, err := os.ReadDir(filepath.Join(stateDir, "restarts")); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(stateDir, "restarts", e.Name())); err == nil {
				if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					st.Restarts[e.Name()] = v
				}
			}
		}
	}

	if b, err := os.ReadFile(filepath.Join(stateDir, "last-run")); err == nil {
		if v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
			st.LastRun = v
		}
	}

	if entries, err := os.ReadDir(stateDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "smart-") {
				continue
			}
			rest := strings.TrimPrefix(e.Name(), "smart-")
			for _, d := range disks {
				prefix := d.Name + "-"
				if strings.HasPrefix(rest, prefix) {
					if b, err := os.ReadFile(filepath.Join(stateDir, e.Name())); err == nil {
						if v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil {
							st.Smart[rest] = v
						}
					}
					break
				}
			}
		}
	}

	return st
}

func saveState(stateDir string, st *State) error {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := filepath.Join(stateDir, "state.json")
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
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

// --- Commands ---

func runCheck(ctx context.Context, cfg Config) error {
	st, err := loadState(cfg.StateDir, cfg.Disks)
	if err != nil {
		return err
	}
	now := cfg.Now().Unix()
	last := st.LastRun
	if last == 0 {
		last = now - 300
	}
	nextLastRun := now
	seen := make(map[string]bool)

	problem := func(key, msg string) {
		seen[key] = true
		if _, active := st.Active[key]; !active {
			if err := cfg.Notifier.Send(ctx, msg); err == nil {
				st.Active[key] = msg
			} else {
				fmt.Fprintf(cfg.ErrOut, "server-alerts: notify %s: %v\n", key, err)
			}
		}
	}

	// 1. Failed systemd units.
	if units, err := cfg.Sys.FailedUnits(ctx); err == nil {
		for _, u := range units {
			logs, _ := cfg.Sys.UnitLogs(ctx, u, 12)
			problem("failed-"+u, fmt.Sprintf("❌ aurea: %s failed\n%s", u, logs))
		}
	} else {
		fmt.Fprintf(cfg.ErrOut, "server-alerts: list failed units: %v\n", err)
	}

	// 2. Restart loops.
	if restarts, err := cfg.Sys.ServiceRestarts(ctx); err == nil {
		ids := make([]string, 0, len(restarts))
		for id := range restarts {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			n := restarts[id]
			prev, ok := st.Restarts[id]
			st.Restarts[id] = n
			if ok && n >= prev+restartLoopDelta {
				problem("looping-"+id, fmt.Sprintf("🔁 aurea: %s restarted %d times in the last few minutes", id, n-prev))
			}
		}
	} else {
		fmt.Fprintf(cfg.ErrOut, "server-alerts: service restarts: %v\n", err)
	}

	// 3. Disk space.
	for _, m := range cfg.Mounts {
		u, err := cfg.Sys.MountUsage(m)
		if err != nil || !u.Mounted {
			continue
		}
		if u.UsedPct >= diskAlertThresholdPct {
			problem(diskFullKey(m), fmt.Sprintf("💾 aurea: %s is %d%% full (%s free)", m, u.UsedPct, formatBytesIEC(u.AvailBytes)))
		}
	}

	// 4. SMART health and key counters per disk.
	watchedIDs := map[int]bool{5: true, 197: true, 198: true, 199: true}
	for _, d := range cfg.Disks {
		if !cfg.Sys.PathExists(d.Device) {
			problem("disk-missing-"+d.Name, fmt.Sprintf("🧲 aurea: the %s disk is missing (%s)", d.Name, d.Device))
			continue
		}
		sd, err := cfg.Sys.Smart(ctx, d.Device)
		if err != nil || sd == nil {
			continue
		}
		if sd.Passed != nil && !*sd.Passed {
			problem("smart-failing-"+d.Name, fmt.Sprintf("🧲 aurea: the %s disk's SMART health check FAILED. Back up and replace it.", d.Name))
		}
		for _, attr := range sd.Attributes {
			if !watchedIDs[attr.ID] {
				continue
			}
			key := d.Name + "-" + attr.Name
			before, hadBefore := st.Smart[key]
			if hadBefore && attr.RawValue > before {
				hint := "the drive is growing bad sectors"
				if attr.ID == 199 {
					hint = "transmission errors: SATA cable or port"
				}
				msg := fmt.Sprintf("🧲 aurea: %s disk %s went %d → %d (%s)", d.Name, attr.Name, before, attr.RawValue, hint)
				if err := cfg.Notifier.Send(ctx, msg); err != nil {
					fmt.Fprintf(cfg.ErrOut, "server-alerts: notify smart %s: %v\n", key, err)
					continue
				}
			}
			st.Smart[key] = attr.RawValue
		}
	}

	// 5. Kernel SATA / I/O errors since last run.
	if n, err := cfg.Sys.KernelDiskErrors(ctx, last); err == nil && n > 0 {
		msg := fmt.Sprintf("⚠️ aurea: %d disk/SATA errors in the kernel log in the last few minutes", n)
		if err := cfg.Notifier.Send(ctx, msg); err != nil {
			fmt.Fprintf(cfg.ErrOut, "server-alerts: notify kernel errors: %v\n", err)
			nextLastRun = last
		}
	}

	// 6. CPU temperature with hysteresis (>= 85°C alerts, <= 79°C clears).
	cpuMax := readCoretempMaxC(cfg.HwmonRoot)
	if cpuMax >= cpuHotAlertC {
		problem("cpu-hot", fmt.Sprintf("🌡️ aurea: CPU at %d°C (check fan/thermal paste)", cpuMax))
	} else if cpuMax > cpuHotClearMaxC {
		if _, active := st.Active["cpu-hot"]; active {
			seen["cpu-hot"] = true
		}
	}

	// 7. Backups: nightly snapshot freshness + laptop pull freshness.
	if cfg.BackupComplete != "" {
		fi, err := os.Stat(cfg.BackupComplete)
		if err != nil || now-fi.ModTime().Unix() > int64(backupSnapshotMaxAge.Seconds()) {
			problem("backup-snapshot-stale", "🗄 aurea: the nightly backup snapshot hasn't completed in over 36 h")
		}
	}
	if cfg.BackupKey != "" {
		if fp, err := sshKeyFingerprint(cfg.BackupKey); err == nil {
			sinceArg := "-5 days"
			if st.LastBackupPull > 0 {
				sinceArg = "@" + strconv.FormatInt(last, 10)
			}
			if ts, err := cfg.Sys.LatestBackupPull(ctx, fp, sinceArg); err == nil && ts > st.LastBackupPull {
				st.LastBackupPull = ts
			}
			if st.LastBackupPull == 0 || now-st.LastBackupPull > int64(backupPullMaxAge.Seconds()) {
				problem("backup-not-pulled", "💻 aurea: the laptop hasn't pulled a backup in 5 days")
			}
		} else {
			fmt.Fprintf(cfg.ErrOut, "server-alerts: parse backup key: %v\n", err)
		}
	}

	// 8. Pending notes left by offline units (e.g. nic-watchdog).
	pendingDir := filepath.Join(cfg.StateDir, "pending")
	if entries, err := os.ReadDir(pendingDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			p := filepath.Join(pendingDir, e.Name())
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			msg := strings.TrimSpace(string(b))
			if msg == "" {
				_ = os.Remove(p)
				continue
			}
			if err := cfg.Notifier.Send(ctx, msg); err == nil {
				_ = os.Remove(p)
			} else {
				fmt.Fprintf(cfg.ErrOut, "server-alerts: notify pending %s: %v\n", e.Name(), err)
			}
		}
	}

	// 9. Resolve cleared problems.
	activeKeys := make([]string, 0, len(st.Active))
	for k := range st.Active {
		activeKeys = append(activeKeys, k)
	}
	sort.Strings(activeKeys)
	for _, k := range activeKeys {
		if seen[k] {
			continue
		}
		firstLine, _, _ := strings.Cut(st.Active[k], "\n")
		if err := cfg.Notifier.Send(ctx, "✅ resolved: "+firstLine); err == nil {
			delete(st.Active, k)
		} else {
			fmt.Fprintf(cfg.ErrOut, "server-alerts: notify resolved %s: %v\n", k, err)
		}
	}

	st.LastRun = nextLastRun
	return saveState(cfg.StateDir, st)
}

func runBoot(ctx context.Context, cfg Config) error {
	uptime, err := readUptimeSeconds(cfg.ProcUptime)
	if err != nil {
		return fmt.Errorf("read uptime: %w", err)
	}
	if uptime > bootUptimeMaxSec {
		return nil
	}
	cfg.Sys.WaitForDNS(ctx, "api.telegram.org")

	watchdogPath := filepath.Join(cfg.StateDir, "watchdog-reboot")
	var how string
	if b, err := os.ReadFile(watchdogPath); err == nil {
		how = fmt.Sprintf("the network watchdog rebooted it (%s)", strings.TrimSpace(string(b)))
		_ = os.Remove(watchdogPath)
	} else if cfg.Sys.PrevBootClean(ctx) {
		how = "the previous shutdown was clean"
	} else {
		how = "the previous boot ended WITHOUT a clean shutdown (power loss, crash or forced power-off)"
	}
	return cfg.Notifier.Send(ctx, "🔌 aurea booted: "+how)
}

func runWeekly(ctx context.Context, cfg Config) error {
	uptime, _ := readUptimeSeconds(cfg.ProcUptime)
	days := uptime / 86400

	failedUnits, _ := cfg.Sys.FailedUnits(ctx)
	cpuMax := readCoretempMaxC(cfg.HwmonRoot)

	rootUsage, _ := cfg.Sys.MountUsage("/")
	var crcParts []string
	for _, d := range cfg.Disks {
		val := "?"
		if sd, err := cfg.Sys.Smart(ctx, d.Device); err == nil && sd != nil {
			for _, a := range sd.Attributes {
				if a.ID == 199 {
					val = strconv.FormatInt(a.RawValue, 10)
					break
				}
			}
		}
		crcParts = append(crcParts, fmt.Sprintf("%s %s", d.Name, val))
	}

	lastBackup := "never"
	if cfg.BackupComplete != "" {
		if b, err := os.ReadFile(cfg.BackupComplete); err == nil && strings.TrimSpace(string(b)) != "" {
			lastBackup = strings.TrimSpace(string(b))
		}
	}

	msg := fmt.Sprintf("📊 aurea weekly\nup %d days, %d failed units, CPU %d°C\ndisk %d%% used, %s free\nSATA CRC errors (total): %s\nlast backup snapshot: %s",
		days, len(failedUnits), cpuMax,
		rootUsage.UsedPct, formatBytesIEC(rootUsage.AvailBytes),
		strings.Join(crcParts, " "),
		lastBackup,
	)
	return cfg.Notifier.Send(ctx, msg)
}

func parseDiskSpecs(raw string) []DiskSpec {
	var out []DiskSpec
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, dev, ok := strings.Cut(part, "=")
		if !ok || name == "" || dev == "" {
			continue
		}
		out = append(out, DiskSpec{Name: name, Device: dev})
	}
	return out
}

func parseCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func loadConfigFromEnv() Config {
	stateDir := os.Getenv("ALERTS_STATE_DIR")
	if stateDir == "" {
		stateDir = os.Getenv("STATE_DIRECTORY")
	}
	if stateDir == "" {
		stateDir = "/var/lib/server-alerts"
	}

	secretFile := os.Getenv("TELEGRAM_SECRET_FILE")
	if secretFile == "" {
		if credDir := os.Getenv("CREDENTIALS_DIRECTORY"); credDir != "" {
			secretFile = filepath.Join(credDir, "telegram")
		} else {
			secretFile = "/run/agenix/telegram-alerts"
		}
	}

	mounts := parseCSV(os.Getenv("ALERTS_MOUNTS"))
	if len(mounts) == 0 {
		mounts = []string{"/", "/srv/jrx"}
	}

	backupComplete := os.Getenv("ALERTS_BACKUP_COMPLETE")
	if backupComplete == "" {
		backupComplete = "/var/backup/aurea/.complete"
	}

	hwmon := os.Getenv("ALERTS_HWMON_ROOT")
	if hwmon == "" {
		hwmon = "/sys/class/hwmon"
	}

	procUptime := os.Getenv("ALERTS_PROC_UPTIME")
	if procUptime == "" {
		procUptime = "/proc/uptime"
	}

	return Config{
		StateDir:       stateDir,
		SecretFile:     secretFile,
		TelegramAPI:    os.Getenv("TELEGRAM_API"),
		Disks:          parseDiskSpecs(os.Getenv("ALERTS_DISKS")),
		Mounts:         mounts,
		BackupComplete: backupComplete,
		BackupKey:      os.Getenv("ALERTS_BACKUP_KEY"),
		HwmonRoot:      hwmon,
		ProcUptime:     procUptime,
		Now:            time.Now,
		Sys:            hostSystem{},
		Out:            os.Stdout,
		ErrOut:         os.Stderr,
	}
}

func main() {
	cfg := loadConfigFromEnv()

	prog := filepath.Base(os.Args[0])
	var cmd string
	var args []string
	if prog == "telegram-notify" {
		cmd = "notify"
		args = os.Args[1:]
	} else {
		if len(os.Args) < 2 {
			fmt.Fprintln(os.Stderr, "usage: server-alerts <check|boot|weekly|notify>")
			os.Exit(2)
		}
		cmd = os.Args[1]
		args = os.Args[2:]
	}

	notifier, err := loadTelegramNotifier(cfg.SecretFile, cfg.TelegramAPI)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	cfg.Notifier = notifier

	ctx := context.Background()
	switch cmd {
	case "check":
		err = runCheck(ctx, cfg)
	case "boot":
		err = runBoot(ctx, cfg)
	case "weekly":
		err = runWeekly(ctx, cfg)
	case "notify":
		err = cfg.Notifier.Send(ctx, strings.Join(args, " "))
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q (expected check|boot|weekly|notify)\n", cmd)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
