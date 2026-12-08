package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeNotifier struct {
	sent []string
	fail bool
}

func (f *fakeNotifier) Send(_ context.Context, msg string) error {
	if f.fail {
		return errors.New("telegram down")
	}
	f.sent = append(f.sent, msg)
	return nil
}

type fakeSystem struct {
	failedUnits      []string
	unitLogs         map[string]string
	restarts         map[string]int
	mounts           map[string]MountUsage
	existingPaths    map[string]bool
	smart            map[string]*SmartData
	kernelDiskErrors int
	backupPullTS     int64
	lastPullSinceArg string
	prevBootClean    bool
}

func newFakeSystem() *fakeSystem {
	return &fakeSystem{
		unitLogs:      make(map[string]string),
		restarts:      make(map[string]int),
		mounts:        make(map[string]MountUsage),
		existingPaths: make(map[string]bool),
		smart:         make(map[string]*SmartData),
	}
}

func (s *fakeSystem) FailedUnits(context.Context) ([]string, error) { return s.failedUnits, nil }
func (s *fakeSystem) UnitLogs(_ context.Context, unit string, _ int) (string, error) {
	return s.unitLogs[unit], nil
}
func (s *fakeSystem) ServiceRestarts(context.Context) (map[string]int, error) {
	out := make(map[string]int, len(s.restarts))
	for k, v := range s.restarts {
		out[k] = v
	}
	return out, nil
}
func (s *fakeSystem) MountUsage(mount string) (MountUsage, error) {
	if u, ok := s.mounts[mount]; ok {
		return u, nil
	}
	return MountUsage{Mounted: false}, nil
}
func (s *fakeSystem) PathExists(path string) bool { return s.existingPaths[path] }
func (s *fakeSystem) Smart(_ context.Context, device string) (*SmartData, error) {
	return s.smart[device], nil
}
func (s *fakeSystem) KernelDiskErrors(context.Context, int64) (int, error) {
	return s.kernelDiskErrors, nil
}
func (s *fakeSystem) LatestBackupPull(_ context.Context, _ string, sinceArg string) (int64, error) {
	s.lastPullSinceArg = sinceArg
	return s.backupPullTS, nil
}
func (s *fakeSystem) PrevBootClean(context.Context) bool     { return s.prevBootClean }
func (s *fakeSystem) WaitForDNS(context.Context, string) bool { return true }

func setCoretemp(t *testing.T, hwmonRoot string, milliC string) {
	t.Helper()
	dir := filepath.Join(hwmonRoot, "hwmon0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte("coretemp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "temp1_input"), []byte(milliC+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCPUHotHysteresisAndTjMaxWrap(t *testing.T) {
	stateDir := t.TempDir()
	hwmon := t.TempDir()
	sys := newFakeSystem()
	notif := &fakeNotifier{}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	cfg := Config{
		StateDir:  stateDir,
		HwmonRoot: hwmon,
		Now:       func() time.Time { return now },
		Notifier:  notif,
		Sys:       sys,
		Out:       &bytes.Buffer{},
		ErrOut:    &bytes.Buffer{},
	}

	// 84°C -> no alert.
	setCoretemp(t, hwmon, "84000")
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 0 {
		t.Fatalf("expected no alert at 84C, got %v", notif.sent)
	}

	// 85°C -> alerts once.
	setCoretemp(t, hwmon, "85000")
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 1 || !strings.Contains(notif.sent[0], "85°C") {
		t.Fatalf("expected 85C alert, got %v", notif.sent)
	}

	// 82°C -> holds alert (no repeat, no resolve).
	setCoretemp(t, hwmon, "82000")
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 1 {
		t.Fatalf("expected hysteresis hold at 82C, got %v", notif.sent)
	}

	// 79°C -> resolves.
	setCoretemp(t, hwmon, "79000")
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 2 || !strings.Contains(notif.sent[1], "✅ resolved:") {
		t.Fatalf("expected resolve at 79C, got %v", notif.sent)
	}

	// Negative DTS wrap (-27°C) -> treated as 100°C and alerts.
	setCoretemp(t, hwmon, "-27000")
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 3 || !strings.Contains(notif.sent[2], "100°C") {
		t.Fatalf("expected 100C alert on negative wrap, got %v", notif.sent)
	}
}

func TestSmartCountersAndRetryOnNotifyFailure(t *testing.T) {
	stateDir := t.TempDir()
	sys := newFakeSystem()
	notif := &fakeNotifier{}
	passed := true
	sys.existingPaths["/dev/disk/system"] = true
	sys.smart["/dev/disk/system"] = &SmartData{
		Passed: &passed,
		Attributes: []SmartAttr{
			{ID: 199, Name: "UDMA_CRC_Error_Count", RawValue: 10},
		},
	}

	cfg := Config{
		StateDir:  stateDir,
		Disks:     []DiskSpec{{Name: "system", Device: "/dev/disk/system"}},
		HwmonRoot: t.TempDir(),
		Now:       func() time.Time { return time.Unix(1_700_000_000, 0) },
		Notifier:  notif,
		Sys:       sys,
		Out:       &bytes.Buffer{},
		ErrOut:    &bytes.Buffer{},
	}

	// Baseline run records 10 without alerting.
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 0 {
		t.Fatalf("unexpected alert on baseline: %v", notif.sent)
	}

	// Increase to 12 while Telegram is down -> baseline must stay 10 so next run retries.
	sys.smart["/dev/disk/system"].Attributes[0].RawValue = 12
	notif.fail = true
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}

	// Telegram recovers -> alert fires showing 10 -> 12 with SATA cable hint.
	notif.fail = false
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 1 || !strings.Contains(notif.sent[0], "10 → 12") || !strings.Contains(notif.sent[0], "SATA cable") {
		t.Fatalf("expected SMART CRC increase alert, got %v", notif.sent)
	}
}

func TestFailedUnitRestartLoopDiskAndPendingNotes(t *testing.T) {
	stateDir := t.TempDir()
	pendingDir := filepath.Join(stateDir, "pending")
	if err := os.MkdirAll(pendingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(pendingDir, "network-1")
	if err := os.WriteFile(notePath, []byte("🌐 aurea's network was down for 4 min"), 0o644); err != nil {
		t.Fatal(err)
	}

	sys := newFakeSystem()
	sys.restarts["foo.service"] = 1
	sys.mounts["/"] = MountUsage{Mounted: true, UsedPct: 92, AvailBytes: 50 * 1024 * 1024 * 1024}
	sys.failedUnits = []string{"broken.service"}
	sys.unitLogs["broken.service"] = "boom"

	notif := &fakeNotifier{}
	cfg := Config{
		StateDir:  stateDir,
		Mounts:    []string{"/"},
		HwmonRoot: t.TempDir(),
		Now:       func() time.Time { return time.Unix(1_700_000_000, 0) },
		Notifier:  notif,
		Sys:       sys,
		Out:       &bytes.Buffer{},
		ErrOut:    &bytes.Buffer{},
	}

	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(notePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pending note to be removed after delivery")
	}
	if len(notif.sent) != 3 {
		t.Fatalf("expected 3 messages (failed, disk, pending), got %d: %v", len(notif.sent), notif.sent)
	}

	// Second run: foo.service jumped +3 restarts; broken.service recovered.
	sys.restarts["foo.service"] = 4
	sys.failedUnits = nil
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(notif.sent[3:], "\n")
	if !strings.Contains(joined, "foo.service restarted 3 times") {
		t.Fatalf("expected restart loop alert, got: %s", joined)
	}
	if !strings.Contains(joined, "✅ resolved: ❌ aurea: broken.service failed") {
		t.Fatalf("expected failed unit resolution, got: %s", joined)
	}
}

func TestLegacyStateMigration(t *testing.T) {
	stateDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(stateDir, "active"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stateDir, "restarts"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(stateDir, "active", "cpu-hot"), []byte("🌡️ aurea: CPU at 87°C"), 0o644)
	_ = os.WriteFile(filepath.Join(stateDir, "restarts", "jrxd.service"), []byte("2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(stateDir, "smart-system-UDMA_CRC_Error_Count"), []byte("42\n"), 0o644)
	_ = os.WriteFile(filepath.Join(stateDir, "smart-UDMA_CRC_Error_Count"), []byte("99\n"), 0o644) // old pre-multidisk file ignored
	_ = os.WriteFile(filepath.Join(stateDir, "last-run"), []byte("1700000100\n"), 0o644)

	st, err := loadState(stateDir, []DiskSpec{{Name: "system", Device: "/dev/sda"}})
	if err != nil {
		t.Fatal(err)
	}
	if st.Active["cpu-hot"] != "🌡️ aurea: CPU at 87°C" {
		t.Fatalf("legacy active not migrated: %#v", st.Active)
	}
	if st.Restarts["jrxd.service"] != 2 {
		t.Fatalf("legacy restarts not migrated: %#v", st.Restarts)
	}
	if st.Smart["system-UDMA_CRC_Error_Count"] != 42 || len(st.Smart) != 1 {
		t.Fatalf("legacy smart not migrated properly: %#v", st.Smart)
	}
	if st.LastRun != 1700000100 {
		t.Fatalf("legacy last-run not migrated: %d", st.LastRun)
	}
}

func TestIncrementalBackupPullCheck(t *testing.T) {
	stateDir := t.TempDir()
	complete := filepath.Join(t.TempDir(), ".complete")
	_ = os.WriteFile(complete, []byte("2026-12-08T03:30:00Z\n"), 0o644)

	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEhcswCE3bAp2cKDa4vwnJQ2hKWIPJBQyvFibolGhpCC roxo@archlinux aurea-backup"
	now := time.Now().Unix()

	sys := newFakeSystem()
	sys.backupPullTS = now - 3600 // pulled 1 hour ago

	notif := &fakeNotifier{}
	cfg := Config{
		StateDir:       stateDir,
		BackupComplete: complete,
		BackupKey:      pubKey,
		HwmonRoot:      t.TempDir(),
		Now:            func() time.Time { return time.Unix(now, 0) },
		Notifier:       notif,
		Sys:            sys,
		Out:            &bytes.Buffer{},
		ErrOut:         &bytes.Buffer{},
	}

	// First run scans "-5 days" and records last pull timestamp.
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if sys.lastPullSinceArg != "-5 days" {
		t.Fatalf("first run should scan -5 days, got %q", sys.lastPullSinceArg)
	}
	if len(notif.sent) != 0 {
		t.Fatalf("expected no backup alert, got %v", notif.sent)
	}

	// Second run 5 minutes later should scan incrementally from @lastRun.
	prevNow := now
	now += 300
	sys.backupPullTS = 0 // no new pull in last 5 min, still fresh from saved timestamp
	if err := runCheck(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if sys.lastPullSinceArg != "@"+strconv.FormatInt(prevNow, 10) {
		t.Fatalf("second run should scan incrementally from @%d, got %q", prevNow, sys.lastPullSinceArg)
	}
	if len(notif.sent) != 0 {
		t.Fatalf("still within 5 days, expected no alert, got %v", notif.sent)
	}
}

func TestSSHKeyFingerprintMatchesSSHKeygen(t *testing.T) {
	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEhcswCE3bAp2cKDa4vwnJQ2hKWIPJBQyvFibolGhpCC roxo@archlinux aurea-backup"
	got, err := sshKeyFingerprint(pubKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	cmd := exec.Command("ssh-keygen", "-lf", "-")
	cmd.Stdin = strings.NewReader(pubKey + "\n")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ssh-keygen: %v", err)
	}
	want := strings.Fields(string(out))[1]
	if got != want {
		t.Fatalf("fingerprint mismatch: got %q want %q", got, want)
	}
}

func TestTelegramNotifierRetriesAndRedactsToken(t *testing.T) {
	var calls atomic.Int32
	var gotText string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			http.Error(w, "temporary", http.StatusBadGateway)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		gotText = r.FormValue("text")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	secretFile := filepath.Join(t.TempDir(), "telegram")
	_ = os.WriteFile(secretFile, []byte("TELEGRAM_BOT_TOKEN=\"12345:SECRETTOKEN\"\nTELEGRAM_CHAT_ID=999\n"), 0o600)

	n, err := loadTelegramNotifier(secretFile, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	n.sleep = func(time.Duration) {}

	longMsg := strings.Repeat("a", 4500)
	if err := n.Send(context.Background(), longMsg); err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", calls.Load())
	}
	if len(gotText) != maxTelegramRunes {
		t.Fatalf("expected truncation to %d chars, got %d", maxTelegramRunes, len(gotText))
	}

	// Verify token is not leaked when server is unreachable.
	n.apiBase = "http://127.0.0.1:1"
	err = n.Send(context.Background(), "hi")
	if err == nil {
		t.Fatal("expected error for closed port")
	}
	if strings.Contains(err.Error(), "SECRETTOKEN") {
		t.Fatalf("error leaked bot token: %v", err)
	}
}

func TestBootAndWeekly(t *testing.T) {
	stateDir := t.TempDir()
	uptimeFile := filepath.Join(t.TempDir(), "uptime")
	_ = os.WriteFile(uptimeFile, []byte("120.5 300.0\n"), 0o644)
	_ = os.WriteFile(filepath.Join(stateDir, "watchdog-reboot"), []byte("gateway unreachable"), 0o644)

	hwmon := t.TempDir()
	setCoretemp(t, hwmon, "55000")

	sys := newFakeSystem()
	sys.mounts["/"] = MountUsage{Mounted: true, UsedPct: 72, AvailBytes: 200 * 1024 * 1024 * 1024}
	sys.smart["/dev/sda"] = &SmartData{
		Attributes: []SmartAttr{{ID: 199, Name: "UDMA_CRC_Error_Count", RawValue: 7}},
	}
	notif := &fakeNotifier{}
	cfg := Config{
		StateDir:   stateDir,
		ProcUptime: uptimeFile,
		HwmonRoot:  hwmon,
		Disks:      []DiskSpec{{Name: "system", Device: "/dev/sda"}},
		Notifier:   notif,
		Sys:        sys,
	}

	if err := runBoot(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 1 || !strings.Contains(notif.sent[0], "network watchdog rebooted it") {
		t.Fatalf("unexpected boot msg: %v", notif.sent)
	}

	if err := runWeekly(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if len(notif.sent) != 2 || !strings.Contains(notif.sent[1], "CPU 55°C") || !strings.Contains(notif.sent[1], "system 7") {
		t.Fatalf("unexpected weekly msg: %v", notif.sent)
	}
}
