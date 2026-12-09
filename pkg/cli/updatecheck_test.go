package cli

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/update"
	"github.com/spf13/cobra"
)

// injectUpdateChecker points the CLI's outdated-version check at a fake
// GitHub API and an isolated cache, and returns a function counting API hits.
func injectUpdateChecker(t *testing.T, latestTag string) *int32 {
	t.Helper()
	var requests int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"` + latestTag + `","assets":[]}`))
	}))
	t.Cleanup(server.Close)
	cache := filepath.Join(t.TempDir(), "update-check.json")
	origChecker := newUpdateChecker
	origVersion := version
	newUpdateChecker = func(currentVersion string, opts ...update.CheckerOption) *update.Checker {
		return update.NewChecker(currentVersion, append(opts,
			update.WithCachePath(cache),
			update.WithCheckClient(update.NewClient(update.WithBaseURL(server.URL))))...)
	}
	t.Cleanup(func() {
		newUpdateChecker = origChecker
		version = origVersion
	})
	return &requests
}

// setVersion sets the CLI version and stamps the test binary as a
// release-pipeline build, matching how the release pipeline injects both
// at build time. Tests that want development-build behavior leave both at
// their defaults.
func setVersion(t *testing.T, value string) {
	t.Helper()
	orig := version
	version = value
	origRelease := update.ReleaseBuild
	update.ReleaseBuild = "true"
	t.Cleanup(func() {
		version = orig
		update.ReleaseBuild = origRelease
	})
}

// runRoot executes args against a fresh root command and returns stdout,
// stderr, and the execution error. Environment variables are cleared first so
// a developer's shell cannot leak into the test; env is applied after the
// clearing so tests can set their own values.
func runRoot(t *testing.T, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	for _, name := range []string{"OSD_PROJECT", "OSD_REGION", "OSD_ENVIRONMENT", "OSD_UPDATE_CHECK", "GCPHCPCTL_PROJECT", "GCPHCPCTL_REGION", "GCPHCPCTL_ENVIRONMENT", "GCPHCPCTL_UPDATE_CHECK"} {
		t.Setenv(name, "")
	}
	for name, value := range env {
		t.Setenv(name, value)
	}
	var out, stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), stderr.String(), err
}

func TestUpdateWarningPrintedWhenOutdated(t *testing.T) {
	requests := injectUpdateChecker(t, "v9.9.9")
	setVersion(t, "v0.1.0")

	_, stderr, err := runRoot(t, nil, "config", "--config", filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(stderr, "warning: osd v0.1.0 is outdated (latest: v9.9.9)") {
		t.Errorf("stderr missing the outdated warning:\n%s", stderr)
	}
	if !strings.Contains(stderr, "osd update") {
		t.Errorf("warning does not suggest the update command:\n%s", stderr)
	}
	if *requests != 1 {
		t.Errorf("API requests = %d, want 1", *requests)
	}
}

func TestUpdateWarningCachedAcrossInvocations(t *testing.T) {
	requests := injectUpdateChecker(t, "v9.9.9")
	setVersion(t, "v0.1.0")

	for i := 0; i < 2; i++ {
		_, stderr, err := runRoot(t, nil, "config", "--config", filepath.Join(t.TempDir(), "missing.yaml"))
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if !strings.Contains(stderr, "outdated") {
			t.Errorf("invocation %d lost the warning:\n%s", i, stderr)
		}
	}
	if *requests != 1 {
		t.Errorf("API requests = %d, want the cache to prevent a refetch", *requests)
	}
}

func TestUpdateWarningSilentWhenCurrent(t *testing.T) {
	requests := injectUpdateChecker(t, "v0.1.0")
	setVersion(t, "v0.1.0")

	_, stderr, err := runRoot(t, nil, "config", "--config", filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if stderr != "" {
		t.Errorf("up-to-date version produced stderr:\n%s", stderr)
	}
	if *requests != 1 {
		t.Errorf("API requests = %d, want 1", *requests)
	}
}

func TestUpdateWarningSkippedForDevelopmentBuilds(t *testing.T) {
	requests := injectUpdateChecker(t, "v9.9.9")
	// version keeps its default "dev" from the unset ldflags variable.

	_, stderr, err := runRoot(t, nil, "config", "--config", filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if stderr != "" {
		t.Errorf("development build produced stderr:\n%s", stderr)
	}
	if *requests != 0 {
		t.Errorf("development build made %d API requests", *requests)
	}
}

func TestUpdateWarningSkipConditions(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		file string
	}{
		{name: "json output", args: []string{"--output", "json"}},
		{name: "yaml output", args: []string{"--output", "yaml"}},
		{name: "environment disables the check", env: map[string]string{"OSD_UPDATE_CHECK": "false"}},
		{name: "legacy environment name disables the check", env: map[string]string{"GCPHCPCTL_UPDATE_CHECK": "false"}},
		{name: "config file disables the check", file: "update_check: false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := injectUpdateChecker(t, "v9.9.9")
			setVersion(t, "v0.1.0")
			args := append([]string{"config"}, tc.args...)
			if tc.file != "" {
				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tc.file), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--config", path)
			} else {
				args = append(args, "--config", filepath.Join(t.TempDir(), "missing.yaml"))
			}

			_, stderr, err := runRoot(t, tc.env, args...)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if strings.Contains(stderr, "outdated") {
				t.Errorf("warning not skipped:\n%s", stderr)
			}
			if *requests != 0 {
				t.Errorf("skipped condition made %d API requests", *requests)
			}
		})
	}
}

func TestUpdateWarningSkippedForUpdateCommand(t *testing.T) {
	requests := injectUpdateChecker(t, "v9.9.9")
	setVersion(t, "v0.1.0")

	root := newRootCmd()
	cfg := &config.Config{Output: "text"}

	// The update command reports version state itself; the warning must not
	// run for it (which would also mean a second GitHub request).
	var stderr bytes.Buffer
	cmd := childCommand(t, root, "update")
	cmd.SetContext(context.Background())
	cmd.SetErr(&stderr)
	maybeWarnOutdated(cmd, cfg)
	if *requests != 0 {
		t.Errorf("update command triggered %d warning requests", *requests)
	}

	// Control: an ordinary command does warn.
	cmd = childCommand(t, root, "config")
	cmd.SetContext(context.Background())
	cmd.SetErr(&stderr)
	maybeWarnOutdated(cmd, cfg)
	if *requests != 1 {
		t.Errorf("config command warning requests = %d, want 1", *requests)
	}
	if !strings.Contains(stderr.String(), "outdated") {
		t.Errorf("config command lost the warning:\n%s", stderr.String())
	}
}

func TestUpdateWarningSkippedForHelpCommand(t *testing.T) {
	requests := injectUpdateChecker(t, "v9.9.9")
	setVersion(t, "v0.1.0")

	_, stderr, err := runRoot(t, nil, "help")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(stderr, "warning: osd") {
		t.Errorf("warning not skipped for the help command:\n%s", stderr)
	}
	if *requests != 0 {
		t.Errorf("help command made %d warning requests", *requests)
	}
}

func TestUpdateWarningInvalidEnvValue(t *testing.T) {
	injectUpdateChecker(t, "v9.9.9")
	setVersion(t, "v0.1.0")
	t.Setenv("OSD_UPDATE_CHECK", "not-a-boolean")

	var out, stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&stderr)
	root.SetArgs([]string{"config", "--config", filepath.Join(t.TempDir(), "missing.yaml")})
	err := root.Execute()
	if err == nil || err.Error() != "OSD_UPDATE_CHECK must be a boolean" {
		t.Fatalf("error = %v, want an invalid boolean error", err)
	}
}

// TestUpdateCommandRegistered checks the update command hangs off the root
// with its flags and advertises the dev-build guard.
func TestUpdateCommandRegistered(t *testing.T) {
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"update", "--help"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	for _, want := range []string{"Update osd to the latest GitHub release", "--check", "--yes", "--force", "SHA256SUMS"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("update help missing %q:\n%s", want, out.String())
		}
	}
}

// TestMaybeWarnOutdatedCommandNames pins the commands whose own output wins
// over the warning.
func TestMaybeWarnOutdatedCommandNames(t *testing.T) {
	for _, name := range []string{"update", "completion", "help", "__complete", "__completeNoDesc", "config"} {
		cmd := &cobra.Command{Use: name}
		if skipped := updateWarningSkipped(cmd); skipped != (name != "config") {
			t.Errorf("updateWarningSkipped(%s) = %t", name, skipped)
		}
	}
}
