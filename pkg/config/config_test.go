package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsProductionEnvironment(t *testing.T) {
	for _, tc := range []struct {
		environment string
		want        bool
	}{
		{environment: "", want: true},
		{environment: "production", want: true},
		{environment: " PROD ", want: true},
		{environment: "prd", want: true},
		{environment: "dev"},
		{environment: "integration"},
		{environment: "stage"},
		{environment: "run.platform-ci"},
	} {
		t.Run(tc.environment, func(t *testing.T) {
			if got := IsProductionEnvironment(tc.environment); got != tc.want {
				t.Errorf("IsProductionEnvironment(%q) = %t, want %t", tc.environment, got, tc.want)
			}
		})
	}
}

func TestLoad_ValidConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("project: my-project\nregion: us-east1\noutput: json\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Project != "my-project" {
		t.Errorf("expected project 'my-project', got %q", cfg.Project)
	}
	if cfg.Region != "us-east1" {
		t.Errorf("expected region 'us-east1', got %q", cfg.Region)
	}
	if cfg.Output != "json" {
		t.Errorf("expected output 'json', got %q", cfg.Output)
	}
}

func TestLoad_Verbosity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    int
		wantErr bool
	}{
		{name: "enabled", content: "verbosity: 6\n", want: 6},
		{name: "disabled", content: "verbosity: 0\n"},
		{name: "low level", content: "verbosity: 5\n", want: 5},
		{name: "high level", content: "verbosity: 10\n", want: 10},
		{name: "absent", content: "project: example\n"},
		{name: "removed key ignored", content: "verbose: true\n"},
		{name: "negative", content: "verbosity: -1\n", wantErr: true},
		{name: "boolean", content: "verbosity: true\n", wantErr: true},
		{name: "fraction", content: "verbosity: 6.5\n", wantErr: true},
		{name: "integral float", content: "verbosity: 6.0\n", wantErr: true},
		{name: "overflow", content: "verbosity: 999999999999999999999999999999\n", wantErr: true},
		{name: "merged integer", content: "defaults: &defaults {verbosity: 6}\n<<: *defaults\n", want: 6},
		{name: "merged fraction", content: "defaults: &defaults {verbosity: 6.5}\n<<: *defaults\n", wantErr: true},
		{name: "aliased integer", content: "level: &level 6\nverbosity: *level\n", want: 6},
		{name: "aliased fraction", content: "level: &level 6.5\nverbosity: *level\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected invalid verbosity error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Verbosity != tc.want {
				t.Errorf("Verbosity = %v, want %v", cfg.Verbosity, tc.want)
			}
		})
	}
}

func TestLoad_APIConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "api_endpoint: https://api.example.com\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.APIEndpoint != "https://api.example.com" {
		t.Errorf("expected api_endpoint 'https://api.example.com', got %q", cfg.APIEndpoint)
	}
}

func TestLoad_RegionAndEnvironment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "region: us-central1\nenvironment: integration\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Region != "us-central1" {
		t.Errorf("expected region 'us-central1', got %q", cfg.Region)
	}
	if cfg.Environment != "integration" {
		t.Errorf("expected environment 'integration', got %q", cfg.Environment)
	}
}

func TestLoad_PartialConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("project: only-project\n"), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Project != "only-project" {
		t.Errorf("expected project 'only-project', got %q", cfg.Project)
	}
	if cfg.Region != "" {
		t.Errorf("expected empty region, got %q", cfg.Region)
	}
	if cfg.Output != "" {
		t.Errorf("expected empty output, got %q", cfg.Output)
	}
}

func TestLoad_FileNotFound(t *testing.T) {
	cfg, err := Load("/nonexistent/path/config.yaml")
	if err != nil {
		t.Fatalf("expected no error for missing file, got: %v", err)
	}
	if cfg.Project != "" || cfg.Region != "" {
		t.Error("expected empty config for missing file")
	}
}

func TestLoad_EmptyPath(t *testing.T) {
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg == nil {
		t.Fatal("expected non-nil config")
	}
}

func TestLoad_InvalidYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("{{invalid yaml:::"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for invalid YAML")
	}
}

func TestLoad_EmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(""), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Project != "" || cfg.Region != "" {
		t.Error("expected empty config for empty file")
	}
}

func TestLoad_ExtraFieldsIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "project: p1\nregion: r1\nunknown_field: value\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Project != "p1" {
		t.Errorf("expected project 'p1', got %q", cfg.Project)
	}
}

func TestDefaultConfigDir(t *testing.T) {
	for _, tc := range []struct {
		name    string
		osdDir  bool
		oldDir  bool
		oldFile bool
		wantDir string
	}{
		{name: "new dir when neither exists", wantDir: ".osd"},
		{name: "legacy directory without config is ignored", oldDir: true, wantDir: ".osd"},
		{name: "legacy config file is ignored", oldDir: true, oldFile: true, wantDir: ".osd"},
		{name: "new dir when both exist", osdDir: true, oldDir: true, wantDir: ".osd"},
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
			if tc.oldFile {
				path := filepath.Join(home, ".gcphcpctl", "config.yaml")
				if err := os.WriteFile(path, []byte("project: legacy-project\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got := DefaultConfigDir()
			if want := filepath.Join(home, tc.wantDir); got != want {
				t.Errorf("DefaultConfigDir() = %q, want %q", got, want)
			}
			cfg, err := Load("")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Project != "" {
				t.Errorf("default config loaded legacy project %q", cfg.Project)
			}
		})
	}
}

func TestDefaultConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	path := DefaultConfigPath()
	if want := filepath.Join(home, ".osd", "config.yaml"); path != want {
		t.Errorf("DefaultConfigPath() = %q, want %q", path, want)
	}
}

func TestLoad_EnvAlias(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"env alias key", "env: dev\n", "dev"},
		{"canonical environment key", "environment: integration\n", "integration"},
		{"canonical wins when both set", "environment: integration\nenv: dev\n", "integration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Environment != tc.want {
				t.Errorf("expected environment %q, got %q", tc.want, cfg.Environment)
			}
		})
	}
}

func TestResolvePrecedence(t *testing.T) {
	file := Config{Project: "file-project", Region: "file-region", Environment: "dev", Output: "json", APIEndpoint: "file-api", OIDCEndpoint: "file-oidc"}
	environment := Config{Project: "env-project", Environment: "stage", APIEndpoint: "env-api"}
	flags := Config{Project: "flag-project", Region: "flag-region", OIDCEndpoint: "flag-oidc"}

	got := Resolve(flags, environment, file, false, false)
	want := Config{Project: "flag-project", Region: "flag-region", Environment: "stage", Output: "json", APIEndpoint: "env-api", OIDCEndpoint: "flag-oidc"}
	if got != want {
		t.Errorf("Resolve() = %+v, want %+v", got, want)
	}
	if file.Project != "file-project" || environment.Project != "env-project" || flags.Project != "flag-project" {
		t.Fatal("Resolve changed a source value")
	}
}

// TestResolveDefaultEnvironment pins the fallback: environment selection stays
// functional through flags, environment variables, and the config file, but an
// unset environment resolves to the production default.
func TestResolveDefaultEnvironment(t *testing.T) {
	if got := Resolve(Config{}, Config{}, Config{}, false, false).Environment; got != DefaultEnvironment {
		t.Errorf("environment = %q, want default %q", got, DefaultEnvironment)
	}
	tests := []struct {
		name string
		flag Config
		env  Config
		file Config
		want string
	}{
		{name: "flag wins", flag: Config{Environment: "flag-env"}, env: Config{Environment: "env-env"}, file: Config{Environment: "file-env"}, want: "flag-env"},
		{name: "environment variable beats file", env: Config{Environment: "env-env"}, file: Config{Environment: "file-env"}, want: "env-env"},
		{name: "config file beats default", file: Config{Environment: "file-env"}, want: "file-env"},
		{name: "explicit API endpoint suppresses the default", flag: Config{APIEndpoint: "https://api.example.com"}, want: ""},
		{name: "explicit environment still wins with an API endpoint", flag: Config{APIEndpoint: "https://api.example.com", Environment: "integration"}, want: "integration"},
		{name: "environment variable still wins with an API endpoint", env: Config{APIEndpoint: "https://api.example.com", Environment: "stage"}, want: "stage"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Resolve(tc.flag, tc.env, tc.file, false, false).Environment; got != tc.want {
				t.Errorf("environment = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveOutput(t *testing.T) {
	file := Config{Output: "json"}
	if got := Resolve(Config{Output: "yaml"}, Config{}, file, false, false).Output; got != "json" {
		t.Errorf("unchanged output flag should use config file, got %q", got)
	}
	if got := Resolve(Config{Output: "yaml"}, Config{}, file, true, false).Output; got != "yaml" {
		t.Errorf("explicit output flag should win, got %q", got)
	}
	if got := Resolve(Config{}, Config{}, file, true, false).Output; got != "" {
		t.Errorf("explicit empty output flag should win, got %q", got)
	}
	if got := Resolve(Config{}, Config{}, Config{}, false, false).Output; got != "text" {
		t.Errorf("default output should be text, got %q", got)
	}
}

func TestFromEnvironment(t *testing.T) {
	values := map[string]string{
		"OSD_PROJECT":       "project",
		"OSD_REGION":        "region",
		"OSD_ENVIRONMENT":   "environment",
		"OSD_API_ENDPOINT":  "api",
		"OSD_OIDC_ENDPOINT": "oidc",
	}
	got, err := FromEnvironment(func(name string) string { return values[name] })
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Project: "project", Region: "region", Environment: "environment", APIEndpoint: "api", OIDCEndpoint: "oidc"}
	if got != want {
		t.Errorf("FromEnvironment() = %+v, want %+v", got, want)
	}
}

// TestFromEnvironmentLegacyNames pins the backward-compatible reads: the old
// GCPHCPCTL_* variables are honored when the corresponding OSD_* variable is
// unset, and the new name wins when both are set.
func TestFromEnvironmentLegacyNames(t *testing.T) {
	legacy := map[string]string{
		"GCPHCPCTL_PROJECT":       "legacy-project",
		"GCPHCPCTL_REGION":        "legacy-region",
		"GCPHCPCTL_ENVIRONMENT":   "legacy-environment",
		"GCPHCPCTL_API_ENDPOINT":  "legacy-api",
		"GCPHCPCTL_OIDC_ENDPOINT": "legacy-oidc",
	}
	got, err := FromEnvironment(func(name string) string { return legacy[name] })
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Project: "legacy-project", Region: "legacy-region", Environment: "legacy-environment", APIEndpoint: "legacy-api", OIDCEndpoint: "legacy-oidc"}
	if got != want {
		t.Errorf("FromEnvironment(legacy) = %+v, want %+v", got, want)
	}

	both := map[string]string{
		"OSD_PROJECT":       "new-project",
		"GCPHCPCTL_PROJECT": "legacy-project",
		"OSD_REGION":        "new-region",
		"GCPHCPCTL_REGION":  "legacy-region",
	}
	got, err = FromEnvironment(func(name string) string { return both[name] })
	if err != nil {
		t.Fatal(err)
	}
	if got.Project != "new-project" || got.Region != "new-region" {
		t.Errorf("OSD_* must win over GCPHCPCTL_*: %+v", got)
	}
}

// TestEnvValue pins the direct os.Getenv-based fallback used for flag
// defaults.
func TestEnvValue(t *testing.T) {
	t.Setenv("OSD_PROJECT", "")
	t.Setenv("GCPHCPCTL_PROJECT", "legacy-project")
	if got := EnvValue("PROJECT"); got != "legacy-project" {
		t.Errorf("EnvValue legacy fallback = %q, want %q", got, "legacy-project")
	}
	t.Setenv("OSD_PROJECT", "new-project")
	if got := EnvValue("PROJECT"); got != "new-project" {
		t.Errorf("EnvValue new-name precedence = %q, want %q", got, "new-project")
	}
}

func TestFromEnvironmentVerbosity(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int
	}{
		{value: "6", want: 6},
		{value: "1", want: 1},
		{value: "0"},
		{value: "10", want: 10},
		{value: ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			cfg, err := FromEnvironment(func(name string) string {
				if name == "OSD_VERBOSITY" {
					return tc.value
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Verbosity != tc.want {
				t.Errorf("Verbosity = %v, want %v", cfg.Verbosity, tc.want)
			}
			if cfg.verbositySet != (tc.value != "") {
				t.Errorf("verbosity presence = %v for %q", cfg.verbositySet, tc.value)
			}
		})
	}
}

// TestFromEnvironmentVerbosityLegacyName pins the backward-compatible read of
// the old GCPHCPCTL_VERBOSITY variable.
func TestFromEnvironmentVerbosityLegacyName(t *testing.T) {
	cfg, err := FromEnvironment(func(name string) string {
		if name == "GCPHCPCTL_VERBOSITY" {
			return "7"
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Verbosity != 7 || !cfg.verbositySet {
		t.Errorf("legacy verbosity = %v (set %t), want 7", cfg.Verbosity, cfg.verbositySet)
	}
}

func TestFromEnvironmentInvalidVerbosityDoesNotEchoValue(t *testing.T) {
	for _, value := range []string{"-1", "true", "false", "6.5", "999999999999999999999999999999", "secret-token\nAuthorization: bearer ***"} {
		t.Run(value, func(t *testing.T) {
			_, err := FromEnvironment(func(name string) string {
				if name == "OSD_VERBOSITY" {
					return value
				}
				return ""
			})
			if err == nil {
				t.Fatal("expected invalid verbosity error")
			}
			if want := "OSD_VERBOSITY must be a nonnegative integer"; err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
			if strings.Contains(err.Error(), value) {
				t.Errorf("error leaks invalid environment value: %q", err)
			}
		})
	}
}

func TestResolveVerbosity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     string
		flag    int
		flagSet bool
		want    int
	}{
		{name: "file", want: 6},
		{name: "environment", env: "9", want: 9},
		{name: "environment zero", env: "0"},
		{name: "flag", env: "9", flag: 8, flagSet: true, want: 8},
		{name: "flag zero", env: "9", flagSet: true},
		{name: "unchanged flag ignored", flag: 10, want: 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			environment, err := FromEnvironment(func(name string) string {
				if name == "GCPHCPCTL_VERBOSITY" {
					return tc.env
				}
				return ""
			})
			if err != nil {
				t.Fatal(err)
			}
			got := Resolve(Config{Verbosity: tc.flag}, environment, Config{Verbosity: 6}, false, tc.flagSet)
			if got.Verbosity != tc.want {
				t.Errorf("Verbosity = %d, want %d", got.Verbosity, tc.want)
			}
		})
	}
}

func TestFromEnvironmentIgnoresRemovedVerbose(t *testing.T) {
	cfg, err := FromEnvironment(func(name string) string {
		if name == "GCPHCPCTL_VERBOSE" {
			return "true"
		}
		return ""
	})
	if err != nil || cfg.Verbosity != 0 || cfg.verbositySet {
		t.Errorf("removed environment variable must not enable tracing: %+v, %v", cfg, err)
	}
}

func TestLoad_UpdateCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    *bool
		wantErr bool
	}{
		{name: "disabled", content: "update_check: false\n", want: boolPtr(false)},
		{name: "enabled", content: "update_check: true\n", want: boolPtr(true)},
		{name: "absent leaves the check enabled", content: "project: example\n"},
		{name: "not a boolean", content: "update_check: maybe\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an invalid update_check error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !boolPtrEqual(cfg.UpdateCheck, tc.want) {
				t.Errorf("UpdateCheck = %v, want %v", boolPtrString(cfg.UpdateCheck), boolPtrString(tc.want))
			}
		})
	}
}

func TestFromEnvironmentUpdateCheck(t *testing.T) {
	for _, tc := range []struct {
		value   string
		want    *bool
		wantErr bool
	}{
		{value: "false", want: boolPtr(false)},
		{value: "0", want: boolPtr(false)},
		{value: "true", want: boolPtr(true)},
		{value: "1", want: boolPtr(true)},
		{value: ""},
		{value: "nope", wantErr: true},
		{value: "secret-token\nAuthorization: bearer ***", wantErr: true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			cfg, err := FromEnvironment(func(name string) string {
				if name == "OSD_UPDATE_CHECK" {
					return tc.value
				}
				return ""
			})
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected an invalid boolean error")
				}
				if want := "OSD_UPDATE_CHECK must be a boolean"; err.Error() != want {
					t.Errorf("error = %q, want %q", err.Error(), want)
				}
				if strings.Contains(err.Error(), tc.value) {
					t.Errorf("error leaks the invalid environment value: %q", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !boolPtrEqual(cfg.UpdateCheck, tc.want) {
				t.Errorf("UpdateCheck = %s, want %s", boolPtrString(cfg.UpdateCheck), boolPtrString(tc.want))
			}
		})
	}
}

func TestResolveUpdateCheck(t *testing.T) {
	disabled := false
	enabled := true
	if got := Resolve(Config{}, Config{}, Config{}, false, false).UpdateCheck; got != nil {
		t.Errorf("default UpdateCheck = %v, want nil", *got)
	}
	if got := Resolve(Config{}, Config{}, Config{UpdateCheck: &disabled}, false, false); !boolPtrEqual(got.UpdateCheck, &disabled) {
		t.Errorf("config file UpdateCheck not honored: %s", boolPtrString(got.UpdateCheck))
	}
	if got := Resolve(Config{}, Config{UpdateCheck: &enabled}, Config{UpdateCheck: &disabled}, false, false); !boolPtrEqual(got.UpdateCheck, &enabled) {
		t.Errorf("environment UpdateCheck did not win over the file: %s", boolPtrString(got.UpdateCheck))
	}
}

func boolPtr(value bool) *bool { return &value }

func boolPtrEqual(got, want *bool) bool {
	if got == nil || want == nil {
		return got == want
	}
	return *got == *want
}

func boolPtrString(value *bool) string {
	if value == nil {
		return "nil"
	}
	return fmt.Sprintf("%t", *value)
}
