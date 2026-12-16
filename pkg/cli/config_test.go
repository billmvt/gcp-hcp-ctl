package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"sigs.k8s.io/yaml"
)

func TestConfigCommandReportsFileStatus(t *testing.T) {
	for _, tc := range []struct {
		name        string
		exists      bool
		legacy      bool
		defaultPath bool
	}{
		{name: "missing explicit config warns and uses effective settings"},
		{name: "missing default config is silent", defaultPath: true},
		{name: "existing default config is reported", exists: true, defaultPath: true},
		{name: "existing config is reported", exists: true},
		{name: "explicit legacy config is supported", exists: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.defaultPath {
				t.Setenv("HOME", dir)
				dir = filepath.Join(dir, ".osd")
			} else if tc.legacy {
				dir = filepath.Join(dir, ".gcphcpctl")
			}
			if tc.exists {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(dir, "config.yaml")
			if tc.exists {
				if err := os.WriteFile(path, []byte("project: file-project\nregion: us-central1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"OSD_PROJECT", "OSD_REGION", "OSD_ENVIRONMENT", "OSD_API_ENDPOINT", "OSD_OIDC_ENDPOINT", "OSD_VERBOSITY", "GCPHCPCTL_PROJECT", "GCPHCPCTL_REGION", "GCPHCPCTL_ENVIRONMENT", "GCPHCPCTL_API_ENDPOINT", "GCPHCPCTL_OIDC_ENDPOINT", "GCPHCPCTL_VERBOSITY"} {
				t.Setenv(name, "")
			}
			t.Setenv("OSD_UPDATE_CHECK", "false")
			t.Setenv("OSD_PROJECT", "env-project")
			var out, stderr bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetErr(&stderr)
			args := []string{"config"}
			if !tc.defaultPath {
				args = append(args, "--config", path)
			}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			wantWarning := ""
			if !tc.exists && !tc.defaultPath {
				wantWarning = "Warning: config file " + path + " does not exist.\n"
			}
			if stderr.String() != wantWarning {
				t.Errorf("stderr = %q, want %q", stderr.String(), wantWarning)
			}
			want := ""
			if tc.exists {
				want = "config file: " + path + "\n\n"
				if !strings.HasPrefix(out.String(), want) {
					t.Fatalf("output = %q, want header %q", out.String(), want)
				}
			} else if strings.Contains(out.String(), "config file:") || strings.Contains(out.String(), "not found") {
				t.Fatalf("missing config file should not produce a header: %q", out.String())
			}
			var effective config.Config
			if err := yaml.Unmarshal([]byte(strings.TrimPrefix(out.String(), want)), &effective); err != nil {
				t.Fatal(err)
			}
			if effective.Project != "env-project" || effective.Environment != "production" {
				t.Errorf("effective configuration lost environment or default values: %+v", effective)
			}
			if tc.exists && effective.Region != "us-central1" {
				t.Errorf("config file region = %q, want us-central1", effective.Region)
			}
			if !tc.exists {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("config command created the missing file or stat failed unexpectedly: %v", err)
				}
			}
		})
	}
}

// runConfigCommand runs osd with the given arguments against configPath and a
// clean OSD_* environment, returning stdout and stderr.
func runConfigCommand(t *testing.T, configPath string, args ...string) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetErr(&stderr)
	root.SetArgs(append(args, "--config", configPath))
	err := root.Execute()
	return out.String(), stderr.String(), err
}

func clearConfigEnvironment(t *testing.T) {
	t.Helper()
	for _, suffix := range []string{"PROJECT", "REGION", "ENVIRONMENT", "API_ENDPOINT", "OIDC_ENDPOINT", "VERBOSITY", "UPDATE_CHECK"} {
		t.Setenv("OSD_"+suffix, "")
		t.Setenv("GCPHCPCTL_"+suffix, "")
	}
	t.Setenv("OSD_UPDATE_CHECK", "false")
}

func TestConfigSetPersists(t *testing.T) {
	clearConfigEnvironment(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("project: sda-ccs-1\nenv: production\nregion: us-east1\n"), 0600); err != nil {
		t.Fatal(err)
	}

	out, stderr, err := runConfigCommand(t, path, "config", "set", "project", "sda-ccs-3")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Updated project in " + path + ".\n"; out != want || stderr != "" {
		t.Errorf("set output = %q, stderr = %q, want %q", out, stderr, want)
	}

	// A one-off flag override does not change the saved value.
	if _, _, err := runConfigCommand(t, path, "config", "--project", "ephemeral"); err != nil {
		t.Fatal(err)
	}
	out, _, err = runConfigCommand(t, path, "config")
	if err != nil {
		t.Fatal(err)
	}
	var effective config.Config
	if err := yaml.Unmarshal([]byte(strings.TrimPrefix(out, "config file: "+path+"\n\n")), &effective); err != nil {
		t.Fatal(err)
	}
	if effective.Project != "sda-ccs-3" || effective.Region != "us-east1" || effective.Environment != "production" {
		t.Errorf("effective configuration = %+v", effective)
	}
}

func TestConfigSetWarnsOnEnvironmentOverride(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv("GCPHCPCTL_REGION", "legacy-region")
	path := filepath.Join(t.TempDir(), "config.yaml")
	_, stderr, err := runConfigCommand(t, path, "config", "set", "region", "us-east1")
	if err != nil {
		t.Fatal(err)
	}
	if want := "Warning: GCPHCPCTL_REGION is set and overrides the config file value.\n"; stderr != want {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
}

func TestConfigSetCorrectsInvalidConfiguration(t *testing.T) {
	clearConfigEnvironment(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("verbosity: -1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runConfigCommand(t, path, "config"); err == nil {
		t.Fatal("config accepted an invalid verbosity")
	}
	if _, _, err := runConfigCommand(t, path, "config", "set", "verbosity", "2"); err != nil {
		t.Fatalf("set could not correct the invalid value: %v", err)
	}
	if _, _, err := runConfigCommand(t, path, "config"); err != nil {
		t.Errorf("config still rejects the corrected file: %v", err)
	}
}

func TestConfigUnset(t *testing.T) {
	clearConfigEnvironment(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("project: p\nregion: r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key  string
		want string
	}{
		{key: "region", want: "Removed region from " + path + ".\n"},
		{key: "region", want: "region is not set in " + path + ".\n"},
	} {
		out, stderr, err := runConfigCommand(t, path, "config", "unset", tc.key)
		if err != nil {
			t.Fatal(err)
		}
		if out != tc.want || stderr != "" {
			t.Errorf("output = %q, stderr = %q, want %q and no warning", out, stderr, tc.want)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "project: p\n" {
		t.Errorf("file = %q", data)
	}
}

func TestConfigUnsetWarnsAboutMergedValue(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		wantOut  string
	}{
		{
			name:     "inherited only",
			existing: "defaults: &base\n  project: shared\n<<: *base\n",
			wantOut:  "project has no direct entry in %s.\n",
		},
		{
			name:     "direct entry removed",
			existing: "defaults: &base\n  project: shared\n<<: *base\nproject: mine\n",
			wantOut:  "Removed project from %s.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnvironment(t)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.existing), 0600); err != nil {
				t.Fatal(err)
			}
			out, stderr, err := runConfigCommand(t, path, "config", "unset", "project")
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf(tc.wantOut, path); out != want {
				t.Errorf("output = %q, want %q", out, want)
			}
			wantWarning := `Warning: project is still set to "shared" through a YAML merge key (<<) in ` + path + "; edit the file to remove it.\n"
			if stderr != wantWarning {
				t.Errorf("stderr = %q, want %q", stderr, wantWarning)
			}
		})
	}
}

func TestConfigRejectsArguments(t *testing.T) {
	clearConfigEnvironment(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, args := range [][]string{
		{"config", "sett", "project", "p"},
		{"config", "set", "project"},
		{"config", "set", "zone", "z"},
		{"config", "unset"},
	} {
		if _, _, err := runConfigCommand(t, path, args...); err == nil {
			t.Errorf("%v succeeded, want an error", args)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("rejected commands created the config file or stat failed: %v", err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stderr closed") }

func TestConfigSetReportsWarningWriteFailure(t *testing.T) {
	clearConfigEnvironment(t)
	t.Setenv("OSD_PROJECT", "env-project")
	path := filepath.Join(t.TempDir(), "config.yaml")
	root := newRootCmd()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(failingWriter{})
	root.SetArgs([]string{"config", "set", "project", "p", "--config", path})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "config file updated") || !strings.Contains(err.Error(), "stderr closed") {
		t.Fatalf("error = %v, want the warning write failure", err)
	}
	data, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != "project: p\n" {
		t.Errorf("file = %q, want the setting saved", data)
	}
}
