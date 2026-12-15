package companion

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSessionPathsFollowConfigDir guards the config-dir resolution for the
// sre-companion session store and readline history: both live under the CLI's
// config directory (~/.osd), even when the legacy directory exists.
func TestSessionPathsFollowConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name    string
		osdDir  bool
		oldDir  bool
		wantDir string
	}{
		{name: "new dir when neither exists", wantDir: ".osd"},
		{name: "legacy dir is ignored", oldDir: true, wantDir: ".osd"},
		{name: "new dir wins when both exist", osdDir: true, oldDir: true, wantDir: ".osd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			if tc.osdDir {
				if err := os.MkdirAll(filepath.Join(home, ".osd"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if tc.oldDir {
				if err := os.MkdirAll(filepath.Join(home, ".gcphcpctl"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			sessionsDir, err := sessionsBaseDir()
			if err != nil {
				t.Fatalf("sessionsBaseDir: %v", err)
			}
			if got, want := sessionsDir, filepath.Join(home, tc.wantDir, "sre-companion", "sessions"); got != want {
				t.Errorf("sessionsBaseDir() = %q, want %q", got, want)
			}
			historyPath, err := historyFilePath()
			if err != nil {
				t.Fatalf("historyFilePath: %v", err)
			}
			if got, want := historyPath, filepath.Join(home, tc.wantDir, "sre-companion", "readline_history"); got != want {
				t.Errorf("historyFilePath() = %q, want %q", got, want)
			}
		})
	}
}

// TestSessionPathsFailWithoutHome guards the fail-loudly behavior when the
// home directory cannot be resolved: the session store, history, and session
// logger must return errors instead of paths relative to the working
// directory.
func TestSessionPathsFailWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")

	if _, err := sessionsBaseDir(); err == nil {
		t.Error("sessionsBaseDir() succeeded without a home directory")
	}
	if _, err := historyFilePath(); err == nil {
		t.Error("historyFilePath() succeeded without a home directory")
	}
	if _, err := NewSessionLogger("test-project"); err == nil {
		t.Error("NewSessionLogger() succeeded without a home directory")
	}
}
