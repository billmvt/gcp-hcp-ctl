package companion

import (
	"os"
	"path/filepath"
	"testing"
)

// TestSessionPathsFollowConfigDir guards the config-dir resolution for the
// sre-companion session store and readline history: both live under the CLI's
// config directory (~/.osd), falling back to the legacy ~/.gcphcpctl when only
// the old directory exists.
func TestSessionPathsFollowConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name    string
		osdDir  bool
		oldDir  bool
		wantDir string
	}{
		{name: "new dir when neither exists", wantDir: ".osd"},
		{name: "legacy dir when only it exists", oldDir: true, wantDir: ".gcphcpctl"},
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
			if got, want := sessionsBaseDir(), filepath.Join(home, tc.wantDir, "sre-companion", "sessions"); got != want {
				t.Errorf("sessionsBaseDir() = %q, want %q", got, want)
			}
			if got, want := historyFilePath(), filepath.Join(home, tc.wantDir, "sre-companion", "readline_history"); got != want {
				t.Errorf("historyFilePath() = %q, want %q", got, want)
			}
		})
	}
}
