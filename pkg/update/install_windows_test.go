//go:build windows

package update

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestInstallWindowsRotation is a native smoke test for the Windows replace
// path: real zip extraction, checksum verification, the .old rotation, and
// the update lock, on a real Windows filesystem. CI runs Unix only, so this
// guards Windows developers running go test ./pkg/update. It replaces a
// plain file rather than a running executable; the running-executable case
// (rename over a live image) is not testable in-process.
func TestInstallWindowsRotation(t *testing.T) {
	assets := releaseAssets(t, []byte("new-binary"))
	server, release, _ := newFakeGitHub(t, "v0.2.0", assets)
	client := NewClient(WithBaseURL(server.URL))

	dir := t.TempDir()
	exe := filepath.Join(dir, "osd.exe")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if _, err := Install(context.Background(), release, &InstallOptions{
		Client:     client,
		Executable: exe,
		Stdout:     &out,
	}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "new-binary" {
		t.Errorf("executable content = %q, want the new binary", got)
	}

	// The previous binary is rotated to .old rather than deleted: the
	// running process keeps its image open, so the backup outlives the swap.
	backup, err := os.ReadFile(exe + ".old")
	if err != nil {
		t.Fatalf("reading the .old backup: %v", err)
	}
	if string(backup) != "old-binary" {
		t.Errorf(".old backup content = %q, want the previous binary", backup)
	}

	// No staging or lock files may survive a successful update.
	for _, pattern := range []string{".osd.update-*", "*.lock"} {
		leftovers, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			t.Fatal(err)
		}
		if len(leftovers) != 0 {
			t.Errorf("%s files left behind: %v", pattern, leftovers)
		}
	}
}
