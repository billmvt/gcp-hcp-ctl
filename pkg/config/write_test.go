package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readTestConfig(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSet(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		key      string
		value    string
		wantKey  string
		want     string
	}{
		{
			name:    "adds a key to an empty file",
			key:     "project",
			value:   "my-project",
			wantKey: "project",
			want:    "project: my-project\n",
		},
		{
			name:     "replaces a value in place and keeps comments, order, and unknown keys",
			existing: "# osd settings\nproject: old # inline\nregion: us-east1\ncustom: kept\n",
			key:      "project",
			value:    "new",
			wantKey:  "project",
			want:     "# osd settings\nproject: new # inline\nregion: us-east1\ncustom: kept\n",
		},
		{
			name:     "appends a new key after existing ones",
			existing: "project: p\n",
			key:      "region",
			value:    "us-central1",
			wantKey:  "region",
			want:     "project: p\nregion: us-central1\n",
		},
		{
			name:     "environment replaces the env alias",
			existing: "env: production\nproject: p\n",
			key:      "environment",
			value:    "integration",
			wantKey:  "environment",
			want:     "environment: integration\nproject: p\n",
		},
		{
			name:     "env key is written as environment and drops duplicates",
			existing: "environment: stage\nproject: p\nenv: production\n",
			key:      "env",
			value:    "integration",
			wantKey:  "environment",
			want:     "environment: integration\nproject: p\n",
		},
		{
			name:     "keeps comments in a file with no settings",
			existing: "# managed by hand\n",
			key:      "region",
			value:    "us-east1",
			wantKey:  "region",
			want:     "# managed by hand\nregion: us-east1\n",
		},
		{
			name:     "replaces a null document",
			existing: "---\n",
			key:      "project",
			value:    "p",
			wantKey:  "project",
			want:     "project: p\n",
		},
		{
			name:     "expands an empty flow mapping",
			existing: "{}\n",
			key:      "project",
			value:    "p",
			wantKey:  "project",
			want:     "project: p\n",
		},
		{
			name:    "lowercases output",
			key:     "output",
			value:   "JSON",
			wantKey: "output",
			want:    "output: json\n",
		},
		{
			name:    "quotes strings that would load as another type",
			key:     "region",
			value:   "true",
			wantKey: "region",
			want:    "region: \"true\"\n",
		},
		{
			name:    "normalizes verbosity",
			key:     "verbosity",
			value:   "07",
			wantKey: "verbosity",
			want:    "verbosity: 7\n",
		},
		{
			name:    "normalizes update_check",
			key:     "update_check",
			value:   "FALSE",
			wantKey: "update_check",
			want:    "update_check: false\n",
		},
		{
			name:     "corrects an invalid verbosity",
			existing: "verbosity: -1\n",
			key:      "verbosity",
			value:    "2",
			wantKey:  "verbosity",
			want:     "verbosity: 2\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t, tc.existing)
			key, err := Set(path, tc.key, tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if key != tc.wantKey {
				t.Errorf("key = %q, want %q", key, tc.wantKey)
			}
			if got := readTestConfig(t, path); got != tc.want {
				t.Errorf("file =\n%s\nwant\n%s", got, tc.want)
			}
			if _, err := Load(path); err != nil {
				t.Errorf("Load rejected the written file: %v", err)
			}
		})
	}
}

func TestSetRoundTripsThroughLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	for _, kv := range [][2]string{
		{"project", "p"},
		{"region", "123"},
		{"env", "integration"},
		{"output", "json"},
		{"verbosity", "6"},
		{"api_endpoint", "https://api.example.com"},
		{"oidc_endpoint", "https://oidc.example.com"},
		{"update_check", "false"},
	} {
		if _, err := Set(path, kv[0], kv[1]); err != nil {
			t.Fatalf("Set(%s): %v", kv[0], err)
		}
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != "p" || cfg.Region != "123" || cfg.Environment != "integration" || cfg.Output != "json" ||
		cfg.Verbosity != 6 || cfg.APIEndpoint != "https://api.example.com" || cfg.OIDCEndpoint != "https://oidc.example.com" ||
		cfg.UpdateCheck == nil || *cfg.UpdateCheck {
		t.Errorf("loaded config = %+v", cfg)
	}
}

func TestSettableKeysOmitsHiddenFlags(t *testing.T) {
	keys := strings.Join(SettableKeys(), ",")
	if keys != "project,region,output,verbosity,update_check" {
		t.Errorf("SettableKeys() = %s", keys)
	}
	for _, key := range []string{"environment", "env", "api_endpoint", "oidc_endpoint"} {
		if _, err := Set(filepath.Join(t.TempDir(), "config.yaml"), key, "v"); err != nil {
			t.Errorf("Set(%s): %v", key, err)
		}
	}
	if _, err := Set(filepath.Join(t.TempDir(), "config.yaml"), "zone", "z"); err == nil || strings.Contains(err.Error(), "api_endpoint") {
		t.Errorf("unknown key error = %v, want one that omits hidden keys", err)
	}
}

func TestSetCreatesMissingFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := Set("", "project", "p"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".osd")
	path := filepath.Join(dir, "config.yaml")
	if got := readTestConfig(t, path); got != "project: p\n" {
		t.Errorf("file = %q", got)
	}
	for _, check := range []struct {
		path string
		want os.FileMode
	}{{dir, 0o700}, {path, 0o600}} {
		info, err := os.Stat(check.path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != check.want {
			t.Errorf("%s mode = %o, want %o", check.path, got, check.want)
		}
	}
}

func TestSetKeepsFileMode(t *testing.T) {
	path := writeTestConfig(t, "project: p\n")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := Set(path, "region", "r"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Errorf("mode = %o, want 640", got)
	}
}

func TestSetFollowsSymlink(t *testing.T) {
	target := writeTestConfig(t, "project: p\n")
	link := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Set(link, "region", "r"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("Set replaced the symlink with a regular file")
	}
	if got := readTestConfig(t, target); got != "project: p\nregion: r\n" {
		t.Errorf("target = %q", got)
	}
}

func TestSetRejectsDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "dotfiles", "config.yaml")
	link := filepath.Join(dir, "config.yaml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err := Set(link, "project", "p")
	if err == nil || !strings.Contains(err.Error(), "symlink to missing target "+target) {
		t.Fatalf("error = %v, want a missing-target error", err)
	}
	info, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Error("Set replaced the dangling symlink with a regular file")
	}
	if _, err := os.Stat(filepath.Dir(target)); !os.IsNotExist(err) {
		t.Errorf("Set created the missing target directory or stat failed: %v", err)
	}
}

func TestSetRejects(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing string
		key      string
		value    string
		wantErr  string
	}{
		{name: "unknown key", key: "zone", value: "z", wantErr: `unknown config key "zone"`},
		{name: "empty value", key: "project", value: "", wantErr: "use 'osd config unset project'"},
		{name: "invalid output", key: "output", value: "xml", wantErr: "output must be one of"},
		{name: "negative verbosity", key: "verbosity", value: "-1", wantErr: "verbosity must be a nonnegative integer"},
		{name: "non-integer verbosity", key: "verbosity", value: "1.5", wantErr: "verbosity must be a nonnegative integer"},
		{name: "invalid update_check", key: "update_check", value: "sometimes", wantErr: "update_check must be a boolean"},
		{name: "unparsable file", existing: "project: [\n", key: "region", value: "r", wantErr: "parsing config"},
		{name: "non-mapping file", existing: "- a\n", key: "region", value: "r", wantErr: "expected a mapping"},
		{name: "multiple documents", existing: "project: a\n---\nproject: b\n", key: "region", value: "r", wantErr: "single YAML document"},
		{name: "other invalid setting", existing: "verbosity: -1\n", key: "project", value: "p", wantErr: "would be invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t, tc.existing)
			_, err := Set(path, tc.key, tc.value)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			if got := readTestConfig(t, path); got != tc.existing {
				t.Errorf("file changed to %q", got)
			}
		})
	}
}

func TestUnset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		existing      string
		key           string
		wantKey       string
		wantRemoved   bool
		wantInherited string
		want          string
	}{
		{
			name:        "removes a key and keeps the rest",
			existing:    "# osd settings\n\nproject: p\nregion: r # inline\n",
			key:         "project",
			wantKey:     "project",
			wantRemoved: true,
			want:        "# osd settings\n\nregion: r # inline\n",
		},
		{
			name:        "removes the comment directly above the key",
			existing:    "project: p\n# the region\nregion: r\n",
			key:         "region",
			wantKey:     "region",
			wantRemoved: true,
			want:        "project: p\n",
		},
		{
			name:        "environment removes the env alias",
			existing:    "env: production\nproject: p\n",
			key:         "environment",
			wantKey:     "environment",
			wantRemoved: true,
			want:        "project: p\n",
		},
		{
			name:     "absent key leaves the file untouched",
			existing: "project:   p\n",
			key:      "region",
			wantKey:  "region",
			want:     "project:   p\n",
		},
		{
			name:          "reports a value inherited through a merge key",
			existing:      "defaults: &base\n  project: shared\n<<: *base\n",
			key:           "project",
			wantKey:       "project",
			wantInherited: "shared",
			want:          "defaults: &base\n  project: shared\n<<: *base\n",
		},
		{
			name:          "reports a merged value exposed by removing the direct entry",
			existing:      "defaults: &base\n  project: shared\n<<: *base\nproject: mine\n",
			key:           "project",
			wantKey:       "project",
			wantRemoved:   true,
			wantInherited: "shared",
			want:          "defaults: &base\n  project: shared\n!!merge <<: *base\n",
		},
		{
			name:          "reports merged values of non-string keys",
			existing:      "defaults: &base\n  update_check: false\n<<: *base\nupdate_check: true\n",
			key:           "update_check",
			wantKey:       "update_check",
			wantRemoved:   true,
			wantInherited: "false",
			want:          "defaults: &base\n  update_check: false\n!!merge <<: *base\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTestConfig(t, tc.existing)
			result, err := Unset(path, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			want := UnsetResult{Key: tc.wantKey, Removed: tc.wantRemoved, Inherited: tc.wantInherited}
			if result != want {
				t.Errorf("Unset = %+v, want %+v", result, want)
			}
			if got := readTestConfig(t, path); got != tc.want {
				t.Errorf("file =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

func TestUnsetMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	result, err := Unset(path, "project")
	if err != nil || result != (UnsetResult{Key: "project"}) {
		t.Fatalf("Unset = (%+v, %v), want an empty result", result, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Unset created the file or stat failed: %v", err)
	}
}

func TestUnsetReportsInvalidFile(t *testing.T) {
	path := writeTestConfig(t, "verbosity: -1\n")
	if _, err := Unset(path, "region"); err == nil || !strings.Contains(err.Error(), "verbosity must be a nonnegative integer") {
		t.Fatalf("error = %v, want the invalid verbosity", err)
	}
}

func TestUnsetUnknownKey(t *testing.T) {
	if _, err := Unset(filepath.Join(t.TempDir(), "config.yaml"), "zone"); err == nil {
		t.Fatal("expected an error for an unknown key")
	}
}

func TestEnvOverride(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string
		env  map[string]string
		want string
	}{
		{name: "unset", key: "project"},
		{name: "OSD name", key: "project", env: map[string]string{"OSD_PROJECT": "p"}, want: "OSD_PROJECT"},
		{name: "legacy name", key: "region", env: map[string]string{"GCPHCPCTL_REGION": "r"}, want: "GCPHCPCTL_REGION"},
		{name: "OSD name wins", key: "region", env: map[string]string{"OSD_REGION": "a", "GCPHCPCTL_REGION": "b"}, want: "OSD_REGION"},
		{name: "env alias", key: "env", env: map[string]string{"OSD_ENVIRONMENT": "e"}, want: "OSD_ENVIRONMENT"},
		{name: "output has no variable", key: "output", env: map[string]string{"OSD_OUTPUT": "json"}},
		{name: "unknown key", key: "zone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := EnvOverride(tc.key, func(name string) string { return tc.env[name] })
			if got != tc.want {
				t.Errorf("EnvOverride(%q) = %q, want %q", tc.key, got, tc.want)
			}
		})
	}
}
