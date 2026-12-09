package update

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestInstallReplacesExecutable(t *testing.T) {
	assets := releaseAssets(t, []byte("new-binary"))
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	dir := t.TempDir()
	exe := filepath.Join(dir, "osd")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	result, err := Install(context.Background(), release, &InstallOptions{
		Client:     client,
		Executable: exe,
		Stdout:     &out,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Errorf("executable content = %q, want the new binary", got)
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	// Go does not report execute bits for regular files on Windows.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Errorf("replaced binary is not executable: %v", info.Mode().Perm())
	}
	leftovers, err := filepath.Glob(filepath.Join(dir, ".osd.update*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("temporary update files left behind: %v", leftovers)
	}
	if result.ToVersion != "v0.2.0" || result.Executable != exe {
		t.Errorf("result = %+v", result)
	}
	if result.AssetName != currentAssetName(t) {
		t.Errorf("result asset = %q", result.AssetName)
	}
	for _, want := range []string{"Downloading", "Checksum verified.", "Updating"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("progress output missing %q:\n%s", want, out.String())
		}
	}
}

func TestInstallWindowsZipArchive(t *testing.T) {
	archive := zipBytes(t, "osd.exe", []byte("new-windows-binary"))
	assets := map[string][]byte{
		"osd_windows_amd64.zip": archive,
		ChecksumsAssetName("v0.2.0"):  []byte(sha256Hex(archive) + "  osd_windows_amd64.zip\n"),
	}
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	dir := t.TempDir()
	exe := filepath.Join(dir, "osd.exe")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(context.Background(), release, &InstallOptions{
		Client:     client,
		GOOS:       "windows",
		GOARCH:     "amd64",
		Executable: exe,
	}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-windows-binary" {
		t.Errorf("executable content = %q", got)
	}
}

func TestInstallChecksumMismatch(t *testing.T) {
	assets := releaseAssets(t, []byte("new-binary"))
	// Corrupt the checksum so the verified archive no longer matches.
	name := currentAssetName(t)
	assets[ChecksumsAssetName("v0.2.0")] = []byte("0000000000000000000000000000000000000000000000000000000000000000  " + name + "\n")
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	exe := filepath.Join(t.TempDir(), "osd")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Install(context.Background(), release, &InstallOptions{Client: client, Executable: exe})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("error = %v, want a checksum mismatch", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "old-binary" {
		t.Error("a failed checksum replaced the executable")
	}
}

func TestInstallMissingChecksumEntry(t *testing.T) {
	assets := releaseAssets(t, []byte("new-binary"))
	assets[ChecksumsAssetName("v0.2.0")] = []byte("0000000000000000000000000000000000000000000000000000000000000000  other.txt\n")
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	exe := filepath.Join(t.TempDir(), "osd")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Install(context.Background(), release, &InstallOptions{Client: client, Executable: exe})
	if err == nil || !strings.Contains(err.Error(), "does not list") {
		t.Fatalf("error = %v, want a missing checksum entry", err)
	}
}

func TestInstallMissingAssets(t *testing.T) {
	// No assets at all: the platform archive is reported missing first.
	server, release, _ := newFakeGitHub(t, "v0.2.0", map[string][]byte{})
	client := NewClient(WithBaseURL(server.URL))
	_, err := Install(context.Background(), release, &InstallOptions{Client: client, Executable: filepath.Join(t.TempDir(), "osd")})
	if err == nil || !strings.Contains(err.Error(), "has no") {
		t.Fatalf("error = %v, want a missing asset error", err)
	}

	// Archive present, checksums missing.
	assets := releaseAssets(t, []byte("new-binary"))
	delete(assets, ChecksumsAssetName("v0.2.0"))
	server, release, _ = newFakeGitHub(t, "v0.2.0", assets)
	_, err = Install(context.Background(), release, &InstallOptions{Client: client, Executable: filepath.Join(t.TempDir(), "osd")})
	if err == nil || !strings.Contains(err.Error(), "SHA256SUMS") {
		t.Fatalf("error = %v, want a missing checksums asset error", err)
	}
}

func TestInstallUnwritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows directory attributes do not deny file creation")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	assets := releaseAssets(t, []byte("new-binary"))
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	dir := t.TempDir()
	exe := filepath.Join(dir, "osd")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err := Install(context.Background(), release, &InstallOptions{Client: client, Executable: exe})
	if err == nil || !strings.Contains(err.Error(), "cannot update the binary") {
		t.Fatalf("error = %v, want an unwritable-directory error", err)
	}
}

func TestAcquireUpdateLock(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "osd")
	lockPath := exe + ".lock"

	lock, err := acquireUpdateLock(exe)
	if err != nil {
		t.Fatalf("acquireUpdateLock: %v", err)
	}

	// A second acquisition while the lock is held must fail without
	// disturbing the holder.
	if _, err := acquireUpdateLock(exe); err == nil || !strings.Contains(err.Error(), "in progress") {
		t.Fatalf("error = %v, want a concurrent-update refusal", err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("failed acquisition disturbed the held lock: %v", err)
	}

	// Releasing the lock allows the next acquisition.
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	lock, err = acquireUpdateLock(exe)
	if err != nil {
		t.Fatalf("acquireUpdateLock after release: %v", err)
	}
	lock.Close()

	// A lock older than the staleness threshold is broken and reacquired.
	stale := time.Now().Add(-(updateLockStaleAfter + time.Minute))
	if err := os.Chtimes(lockPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	lock, err = acquireUpdateLock(exe)
	if err != nil {
		t.Fatalf("acquireUpdateLock over a stale lock: %v", err)
	}
	lock.Close()
}
