package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGeckoRegistrationHelpAndValidation(t *testing.T) {
	t.Setenv("OSD_UPDATE_CHECK", "false")
	t.Setenv("OSD_PROJECT", "")
	t.Setenv("OSD_REGION", "")
	t.Setenv("OSD_VERBOSITY", "0")
	t.Setenv("GCPHCPCTL_PROJECT", "")
	t.Setenv("GCPHCPCTL_REGION", "")
	t.Setenv("GCPHCPCTL_VERBOSITY", "0")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "no-credentials.json"))
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("update_check: false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"gecko-get", "gecko-delete"} {
		t.Run(verb, func(t *testing.T) {
			root := newRootCmd()
			out, stderr := new(bytes.Buffer), new(bytes.Buffer)
			root.SetOut(out)
			root.SetErr(stderr)
			args := []string{"ops", verb, "--help"}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"<resource-type>", "Currently supported resource types: rolebindings.", "--project-namespace", "--timeout", "--project", "--region", "--output"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("help missing %s", want)
				}
			}
			if strings.Contains(out.String(), "gcphcpctl") {
				t.Fatal("Gecko help retains the old binary name")
			}
			if (verb == "gecko-delete") != strings.Contains(out.String(), "--force") {
				t.Fatal("force flag must be delete-local")
			}
			if (verb == "gecko-delete") != strings.Contains(out.String(), "--pam-entitlement") {
				t.Fatal("PAM flag must be delete-local")
			}
			for _, forbidden := range []string{"--reason", "--pam-duration", "--namespace", "--selector", "--all"} {
				if strings.Contains(out.String(), forbidden) {
					t.Fatalf("unexpected flag %s", forbidden)
				}
			}
			root = newRootCmd()
			out.Reset()
			stderr.Reset()
			root.SetOut(out)
			root.SetErr(stderr)
			args = []string{"ops", verb, "rolebindings", "binding", "--project", "infra-project", "--region", "us-central1", "--config", path, "--output", "json"}
			root.SetArgs(args)
			if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "--project-namespace") {
				t.Fatalf("missing namespace must fail locally: %v", err)
			}
			if out.Len() != 0 {
				t.Fatal("validation failure wrote stdout")
			}
		})
	}
}
