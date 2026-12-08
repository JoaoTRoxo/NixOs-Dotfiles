package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type fakeRclone struct {
	objects     map[string][]byte
	md5Override map[string]string
	uploadCalls int
	onUpload    func(remotePath string)
}

func newFakeRclone() *fakeRclone {
	return &fakeRclone{
		objects:     make(map[string][]byte),
		md5Override: make(map[string]string),
	}
}

func (f *fakeRclone) Upload(_ context.Context, remotePath string, writeFn func(w io.Writer) error) error {
	f.uploadCalls++
	var buf bytes.Buffer
	if err := writeFn(&buf); err != nil {
		return err
	}
	f.objects[remotePath] = buf.Bytes()
	if f.onUpload != nil {
		f.onUpload(remotePath)
	}
	return nil
}

func (f *fakeRclone) MD5Sum(_ context.Context, remotePath string) (string, error) {
	if s, ok := f.md5Override[remotePath]; ok {
		return s, nil
	}
	data, ok := f.objects[remotePath]
	if !ok {
		return "", errors.New("object not found")
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:]), nil
}

func writeTestFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func readTarEntries(t *testing.T, raw []byte) map[string]string {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(raw))
	out := make(map[string]string)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("read tar body %s: %v", hdr.Name, err)
		}
		out[hdr.Name] = string(body)
	}
	return out
}

func TestOffloadUploadVerifyAndPrune(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	rc := newFakeRclone()

	// Today: 2026-12-08, retainDays=3 -> cutoff=2026-12-05.
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	// Old day (<= cutoff): should upload, verify, and prune.
	// Includes an outcome_* symbol whose empty parent dirs should also be pruned.
	oldRegular := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-04/00.jrxraw.zst", "btc-trades-04")
	oldOutcome := writeTestFile(t, dataDir, "hyperliquid/outcome_12345/l2Book/2026-12-04/00.jrxraw.zst", "outcome-04")

	// Buffer day (> cutoff, < today): should upload and verify, NOT prune.
	bufFile := writeTestFile(t, dataDir, "binance/BTCUSDT/trade/2026-12-07/00.jrxraw.zst", "binance-07")

	// Today: must never be touched.
	todayFile := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-08/00.jrxraw.zst", "btc-today")

	var out bytes.Buffer
	cfg := Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RetainDays: 3,
		BWLimit:    "5M",
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
		Rclone:     rc,
	}

	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run failed: %v\n%s", err, out.String())
	}

	if rc.uploadCalls != 2 {
		t.Fatalf("expected 2 uploads, got %d", rc.uploadCalls)
	}

	// Verify tar contents for 2026-12-04.
	tar04 := readTarEntries(t, rc.objects["gdrive:jrx/raw/days/2026-12-04.tar"])
	if len(tar04) != 2 ||
		tar04["hyperliquid/BTC/trades/2026-12-04/00.jrxraw.zst"] != "btc-trades-04" ||
		tar04["hyperliquid/outcome_12345/l2Book/2026-12-04/00.jrxraw.zst"] != "outcome-04" {
		t.Fatalf("unexpected tar04 entries: %#v", tar04)
	}

	// Verify old files were pruned.
	if _, err := os.Stat(oldRegular); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be pruned", oldRegular)
	}
	if _, err := os.Stat(oldOutcome); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be pruned", oldOutcome)
	}
	// outcome_12345 directory should be removed when empty, while BTC/trades stays.
	if _, err := os.Stat(filepath.Join(dataDir, "hyperliquid/outcome_12345")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected empty outcome_12345 dir to be removed")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "hyperliquid/BTC/trades")); err != nil {
		t.Fatalf("expected BTC/trades parent dir to remain: %v", err)
	}

	// Buffer day and today remain on disk.
	if _, err := os.Stat(bufFile); err != nil {
		t.Fatalf("buffer file should remain: %v", err)
	}
	if _, err := os.Stat(todayFile); err != nil {
		t.Fatalf("today file should remain: %v", err)
	}

	// Receipts exist.
	if _, err := os.Stat(filepath.Join(stateDir, "receipts/2026-12-07.md5")); err != nil {
		t.Fatalf("missing receipt md5: %v", err)
	}

	// Second run on 2026-12-10: 2026-12-07 is now <= cutoff (2026-12-07),
	// should NOT re-upload (receipt + remote MD5 match), and SHOULD prune it.
	cfg.Now = func() time.Time { return time.Date(2026, 12, 10, 1, 15, 0, 0, time.UTC) }
	cfg.OnlyDay = "2026-12-07"
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if rc.uploadCalls != 2 {
		t.Fatalf("expected no re-upload for already verified day, got %d uploads", rc.uploadCalls)
	}
	if _, err := os.Stat(bufFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 2026-12-07 to be pruned on second run")
	}
}

func TestSkipsTmpAndLockedDays(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	rc := newFakeRclone()
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	// Day with .tmp file -> skipped.
	writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-02/00.jrxraw.zst", "ok")
	writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-02/01.jrxraw.zst.tmp", "partial")

	// Day with exclusive flock -> skipped.
	lockedPath := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-03/00.jrxraw.zst", "live")
	lf, err := os.OpenFile(lockedPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)

	var out bytes.Buffer
	err = run(context.Background(), Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RetainDays: 3,
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
		Rclone:     rc,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rc.uploadCalls != 0 {
		t.Fatalf("expected 0 uploads, got %d\n%s", rc.uploadCalls, out.String())
	}
	if !strings.Contains(out.String(), "temporary file") || !strings.Contains(out.String(), "locked by jrxd") {
		t.Fatalf("expected skip reasons in log, got:\n%s", out.String())
	}
}

func TestAbortsPruneIfFileBecomesLockedDuringUpload(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	rc := newFakeRclone()
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	path := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-01/00.jrxraw.zst", "data")

	var lockFile *os.File
	rc.onUpload = func(string) {
		var err error
		lockFile, err = os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Errorf("open for lock: %v", err)
			return
		}
		if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Errorf("flock: %v", err)
		}
	}
	defer func() {
		if lockFile != nil {
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			_ = lockFile.Close()
		}
	}()

	var out bytes.Buffer
	err := run(context.Background(), Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RetainDays: 3,
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
		Rclone:     rc,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file became locked and must NOT have been pruned: %v", err)
	}
	if !strings.Contains(out.String(), "aborting prune") {
		t.Fatalf("expected aborting prune message, got:\n%s", out.String())
	}
}

func TestMD5MismatchFailsWithoutReceiptOrPrune(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	rc := newFakeRclone()
	rc.md5Override["gdrive:jrx/raw/days/2026-12-01.tar"] = "00000000000000000000000000000000"

	path := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-01/00.jrxraw.zst", "data")
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	var out bytes.Buffer
	err := run(context.Background(), Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RetainDays: 3,
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
		Rclone:     rc,
	})
	if err == nil || !strings.Contains(err.Error(), "MD5 mismatch") {
		t.Fatalf("expected MD5 mismatch error, got: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("local file must remain on MD5 mismatch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "receipts/2026-12-01.md5")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("receipt must not be written on MD5 mismatch")
	}
}

func TestDryRunMakesNoChanges(t *testing.T) {
	dataDir := t.TempDir()
	stateDir := t.TempDir()
	rc := newFakeRclone()
	path := writeTestFile(t, dataDir, "hyperliquid/BTC/trades/2026-12-01/00.jrxraw.zst", "data")
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	var out bytes.Buffer
	err := run(context.Background(), Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RetainDays: 3,
		DryRun:     true,
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
		Rclone:     rc,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if rc.uploadCalls != 0 {
		t.Fatalf("dry-run must not upload, got %d calls", rc.uploadCalls)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("dry-run must not prune: %v", err)
	}
	if !strings.Contains(out.String(), "[dry-run]") {
		t.Fatalf("expected [dry-run] output, got:\n%s", out.String())
	}
}

func TestExecRcloneEndToEnd(t *testing.T) {
	// Exercise the real execRclone streaming path against a tiny fake rclone script.
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	stateDir := filepath.Join(tmp, "state")
	storeDir := filepath.Join(tmp, "remote")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(storeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "rclone.conf"), []byte("[gdrive]\ntype = drive\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(tmp, "rclone")
	script := `#!/bin/sh
set -eu
cmd="$1"; shift
target=""
for arg in "$@"; do target="$arg"; done
base=$(basename "$target")
dest="` + storeDir + `/$base"
case "$cmd" in
  rcat)
    cat > "$dest"
    ;;
  md5sum)
    [ -f "$dest" ] || exit 1
    md5sum "$dest"
    ;;
  *)
    exit 2
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	p := writeTestFile(t, dataDir, "binance/BTCUSDT/trade/2026-12-01/00.jrxraw.zst", "hello-market-data")
	now := func() time.Time { return time.Date(2026, 12, 8, 1, 15, 0, 0, time.UTC) }

	var out bytes.Buffer
	err := run(context.Background(), Config{
		DataDir:    dataDir,
		Remote:     "gdrive:jrx/raw",
		StateDir:   stateDir,
		RcloneBin:  fakeBin,
		RetainDays: 3,
		BWLimit:    "5M",
		Now:        now,
		Out:        &out,
		ErrOut:     &out,
	})
	if err != nil {
		t.Fatalf("e2e run failed: %v\n%s", err, out.String())
	}

	rawTar, err := os.ReadFile(filepath.Join(storeDir, "2026-12-01.tar"))
	if err != nil {
		t.Fatalf("read uploaded tar: %v", err)
	}
	entries := readTarEntries(t, rawTar)
	if entries["binance/BTCUSDT/trade/2026-12-01/00.jrxraw.zst"] != "hello-market-data" {
		t.Fatalf("unexpected e2e tar entries: %#v", entries)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected e2e file to be pruned")
	}
}
