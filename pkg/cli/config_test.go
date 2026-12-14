package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"sigs.k8s.io/yaml"
)

func TestConfigCommandReportsFileStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		exists bool
		legacy bool
	}{
		{name: "missing config uses effective settings"},
		{name: "existing config is reported", exists: true},
		{name: "explicit legacy config is supported", exists: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.legacy {
				dir = filepath.Join(dir, ".gcphcpctl")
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
			var out bytes.Buffer
			root := newRootCmd()
			root.SetOut(&out)
			root.SetArgs([]string{"config", "--config", path})
			if err := root.Execute(); err != nil {
				t.Fatal(err)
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
