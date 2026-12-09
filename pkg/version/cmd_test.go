package version

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	"sigs.k8s.io/yaml"
)

func versionTestClient(t *testing.T, handler http.HandlerFunc) *platformapi.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := platformapi.NewClientForTest(server.URL, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func writeVersionFixture(t *testing.T, w http.ResponseWriter, body []byte) {
	t.Helper()
	if _, err := w.Write(body); err != nil {
		t.Errorf("writing response fixture: %v", err)
	}
}

func executeVersionTestCommand(t *testing.T, client *platformapi.Client, args ...string) (error, string, string) {
	return executeVersionTestCommandWithFormat(t, client, "", args...)
}

func executeVersionTestCommandWithFormat(t *testing.T, client *platformapi.Client, configuredFormat string, args ...string) (error, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := &cobra.Command{Use: "osd", SilenceUsage: true}
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	var outputFormat string
	root.PersistentFlags().StringVarP(&outputFormat, "output", "o", "text", "Output format")
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if configuredFormat != "" && !cmd.Flags().Changed("output") {
			return root.PersistentFlags().Lookup("output").Value.Set(configuredFormat)
		}
		return nil
	}
	group := NewVersionCmd()
	group.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := root.PersistentPreRunE(cmd, nil); err != nil {
			return err
		}
		cmd.SetContext(context.WithValue(cmd.Context(), clientKey, client))
		return nil
	}
	root.AddCommand(group)
	root.SetArgs(append([]string{"versions"}, args...))
	err := root.Execute()
	return err, stdout.String(), stderr.String()
}

type failingVersionWriter struct{ err error }

func (w failingVersionWriter) Write([]byte) (int, error) { return 0, w.err }

func TestVersionListReturnsWarningWriteError(t *testing.T) {
	want := errors.New("stderr unavailable")
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/channels") {
			w.WriteHeader(http.StatusInternalServerError)
			writeVersionFixture(t, w, []byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError"}`))
			return
		}
		writeVersionFixture(t, w, []byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"VersionList","items":[{"metadata":{"name":"5.0.14"}}]}`))
	})
	cmd := newListCmd()
	cmd.SetContext(context.WithValue(context.Background(), clientKey, client))
	cmd.SetOut(io.Discard)
	cmd.SetErr(failingVersionWriter{err: want})
	cmd.Flags().String("output", "text", "Output format")
	if err := cmd.Execute(); !errors.Is(err, want) {
		t.Fatalf("error = %v, want %v", err, want)
	}
}

func TestVersionCommandsUseConfiguredOutput(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/gcp.managed.openshift.io/v1/versions":
			writeVersionFixture(t, w, []byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"VersionList","items":[{"metadata":{"name":"5.0.14"},"spec":{"channelGroups":["stable"]}}]}`))
		case "/apis/gcp.managed.openshift.io/v1/versions/5.0.14":
			writeVersionFixture(t, w, []byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"Version","metadata":{"name":"5.0.14"},"spec":{"channelGroups":["stable"]}}`))
		default:
			t.Errorf("unexpected request path: %s", r.URL.Path)
		}
	})
	for _, tc := range []struct {
		name, format, want string
		args               []string
	}{
		{name: "configured list JSON", format: "json", args: []string{"list"}, want: `"kind": "VersionList"`},
		{name: "configured get YAML", format: "yaml", args: []string{"get", "5.0.14"}, want: "kind: Version"},
		{name: "explicit output overrides config", format: "yaml", args: []string{"get", "5.0.14", "-o", "json"}, want: `"kind": "Version"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err, stdout, stderr := executeVersionTestCommandWithFormat(t, client, tc.format, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			if stderr != "" {
				t.Errorf("stderr = %q", stderr)
			}
			if !strings.Contains(stdout, tc.want) {
				t.Errorf("output missing %q:\n%s", tc.want, stdout)
			}
		})
	}
}

func TestVersionListCommand(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/apis/gcp.managed.openshift.io/v1/versions":
			writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"VersionList",
  "items":[
    {"metadata":{"name":"5.0.10"},"spec":{"channelGroups":["fast","stable"]}},
    {"metadata":{"name":"5.0.2"},"spec":{"channelGroups":["candidate","stable"]}}
  ]
}`))
		case "/apis/gcp.managed.openshift.io/v1/channels":
			writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"ChannelList",
  "items":[
    {"metadata":{"name":"stable"},"spec":{"installDefaultVersion":"5.0.10","fleetMinorVersion":"5.0"}}
  ]
}`))
		default:
			t.Errorf("path = %q", r.URL.Path)
		}
	})

	err, stdout, stderr := executeVersionTestCommand(t, client, "list")
	if err != nil {
		t.Fatalf("executing command: %v", err)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr: %q", stderr)
	}
	for _, want := range []string{"VERSION", "CHANNEL GROUPS", "5.0.2", "candidate, stable", "5.0.10", "fast, stable (default)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Index(stdout, "5.0.2") > strings.Index(stdout, "5.0.10") {
		t.Errorf("versions are not semantically ordered:\n%s", stdout)
	}
}

func TestVersionListMixedNamesHaveConsistentOrder(t *testing.T) {
	for _, names := range [][]string{
		{"5.0.2", "5.0.10", "5.0.11x"},
		{"5.0.2", "5.0.11x", "5.0.10"},
		{"5.0.10", "5.0.2", "5.0.11x"},
		{"5.0.10", "5.0.11x", "5.0.2"},
		{"5.0.11x", "5.0.2", "5.0.10"},
		{"5.0.11x", "5.0.10", "5.0.2"},
	} {
		t.Run(strings.Join(names, "_"), func(t *testing.T) {
			client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/channels") {
					writeVersionFixture(t, w, []byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"ChannelList","items":[]}`))
					return
				}
				items := make([]string, len(names))
				for i, name := range names {
					items[i] = fmt.Sprintf(`{"metadata":{"name":%q}}`, name)
				}
				writeVersionFixture(t, w, []byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"VersionList","items":[`+strings.Join(items, ",")+`]}`))
			})
			for _, format := range []string{"text", "json", "yaml"} {
				t.Run(format, func(t *testing.T) {
					err, stdout, stderr := executeVersionTestCommand(t, client, "list", "-o", format)
					if err != nil {
						t.Fatal(err)
					}
					if stderr != "" {
						t.Errorf("unexpected stderr: %q", stderr)
					}
					var got []string
					if format == "text" {
						for _, line := range strings.Split(strings.TrimSpace(stdout), "\n")[1:] {
							got = append(got, strings.Fields(line)[0])
						}
					} else {
						var versions gcpv1.VersionList
						if err := yaml.Unmarshal([]byte(stdout), &versions); err != nil {
							t.Fatal(err)
						}
						for _, version := range versions.Items {
							got = append(got, version.Name)
						}
					}
					if want := "5.0.2,5.0.10,5.0.11x"; strings.Join(got, ",") != want {
						t.Errorf("ordering = %v, want %s", got, want)
					}
				})
			}
		})
	}
}

func TestVersionListCommandContinuesWhenChannelsFail(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/channels") {
			w.WriteHeader(http.StatusInternalServerError)
			writeVersionFixture(t, w, []byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError"}`))
			return
		}
		writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"VersionList",
  "items":[{"metadata":{"name":"5.0.14"},"spec":{"channelGroups":["stable"]}}]
}`))
	})

	err, stdout, stderr := executeVersionTestCommand(t, client, "list")
	if err != nil {
		t.Fatalf("executing command: %v", err)
	}
	if !strings.Contains(stdout, "5.0.14") || !strings.Contains(stdout, "stable") {
		t.Errorf("version output missing after channel failure:\n%s", stdout)
	}
	if !strings.Contains(stderr, "Warning: unable to load channel defaults") {
		t.Errorf("warning missing from stderr: %q", stderr)
	}
}

func TestVersionGetCommandYAML(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/gcp.managed.openshift.io/v1/versions/5.0.14" {
			t.Errorf("path = %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"Version",
  "metadata":{"name":"5.0.14","managedFields":[{"manager":"gecko-controllers","fieldsV1":{"f:spec":{"f:releaseImage":{}}}}]},
  "spec":{"channelGroups":["stable"]}
}`))
	})

	err, stdout, stderr := executeVersionTestCommand(t, client, "get", "5.0.14", "-o", "yaml")
	if err != nil {
		t.Fatalf("executing command: %v", err)
	}
	if stderr != "" {
		t.Errorf("unexpected stderr: %q", stderr)
	}
	for _, want := range []string{
		"apiVersion: gcp.managed.openshift.io/v1",
		"kind: Version",
		"name: 5.0.14",
		"channelGroups:",
		"- stable",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}
	for _, unwanted := range []string{"managedFields", "releaseImage"} {
		if strings.Contains(stdout, unwanted) {
			t.Errorf("output contains %q:\n%s", unwanted, stdout)
		}
	}
}

func TestVersionGetCommandNotFound(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		writeVersionFixture(t, w, []byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound"}`))
	})

	err, stdout, _ := executeVersionTestCommand(t, client, "get", "5.0.99")
	if err == nil || err.Error() != `getting version "5.0.99": not found` {
		t.Fatalf("error = %v", err)
	}
	if stdout != "" {
		t.Errorf("unexpected stdout: %q", stdout)
	}
}

func TestVersionListCommandAPIError(t *testing.T) {
	client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/gcp.managed.openshift.io/v1/versions" {
			t.Errorf("unexpected request path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		writeVersionFixture(t, w, []byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"InternalError"}`))
	})
	for _, format := range []string{"text", "json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			err, stdout, _ := executeVersionTestCommand(t, client, "list", "-o", format)
			if err == nil || !strings.HasPrefix(err.Error(), "listing versions: ") {
				t.Fatalf("error = %v, want version-list failure", err)
			}
			var httpErr *platformapi.HTTPError
			if !errors.As(err, &httpErr) || httpErr.StatusCode() != http.StatusInternalServerError {
				t.Fatalf("error = %v, want wrapped HTTP 500", err)
			}
			if stdout != "" {
				t.Errorf("unexpected stdout: %q", stdout)
			}
		})
	}
}

type fakeRegionResolver struct {
	info  discovery.RegionInfo
	err   error
	calls int
	cfg   *config.Config
}

func (f *fakeRegionResolver) Region(_ context.Context, cfg *config.Config) (discovery.RegionInfo, error) {
	f.calls++
	f.cfg = cfg
	return f.info, f.err
}

// newVersionResolutionRoot builds a minimal root with the persistent flags the
// versions pre-run reads. The optional client is injected by the root pre-run,
// mirroring the real parent hook, so resolution is exercised without credentials.
func newVersionResolutionRoot(resolver regionResolver, client *platformapi.Client) *cobra.Command {
	root := &cobra.Command{Use: "osd", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String("api-endpoint", "", "")
	root.PersistentFlags().String("project", "", "")
	root.PersistentFlags().String("environment", "", "")
	root.PersistentFlags().String("region", "", "")
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if client != nil {
			cmd.SetContext(context.WithValue(cmd.Context(), clientKey, client))
		}
		return nil
	}
	group := newCommand(resolver)
	group.AddCommand(&cobra.Command{Use: "probe", Run: func(*cobra.Command, []string) {}})
	root.AddCommand(group)
	return root
}

func TestVersionEndpointResolution(t *testing.T) {
	testClient, err := platformapi.NewClientForTest("http://127.0.0.1:1", "my-project")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("discovers the endpoint when none is explicit", func(t *testing.T) {
		resolver := &fakeRegionResolver{info: discovery.RegionInfo{PlatformAPIEndpoint: "https://discovered.example.com"}}
		root := newVersionResolutionRoot(resolver, testClient)
		root.SetArgs([]string{"versions", "probe", "--environment", "integration", "--region", "us-central1"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if resolver.calls != 1 {
			t.Fatalf("resolver calls = %d, want 1", resolver.calls)
		}
		if resolver.cfg == nil || resolver.cfg.Environment != "integration" || resolver.cfg.Region != "us-central1" {
			t.Fatalf("resolver config = %+v", resolver.cfg)
		}
	})

	t.Run("explicit endpoint skips discovery", func(t *testing.T) {
		resolver := &fakeRegionResolver{err: errors.New("must not resolve")}
		root := newVersionResolutionRoot(resolver, testClient)
		root.SetArgs([]string{"versions", "probe", "--api-endpoint", "https://explicit.example.com", "--region", "us-central1"})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if resolver.calls != 0 {
			t.Fatalf("resolver calls = %d, want 0", resolver.calls)
		}
	})

	t.Run("discovery failure is returned", func(t *testing.T) {
		resolver := &fakeRegionResolver{err: errors.New("discovery unavailable")}
		root := newVersionResolutionRoot(resolver, nil)
		root.SetArgs([]string{"versions", "probe", "--region", "us-central1"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "discovery unavailable") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("missing endpoint is actionable without naming hidden flags", func(t *testing.T) {
		resolver := &fakeRegionResolver{}
		root := newVersionResolutionRoot(resolver, nil)
		root.SetArgs([]string{"versions", "probe", "--region", "us-central1"})
		err := root.Execute()
		if err == nil || !strings.Contains(err.Error(), "no platform API endpoint available") {
			t.Fatalf("error = %v", err)
		}
		if strings.Contains(err.Error(), "--api-endpoint") {
			t.Fatalf("error names hidden flag: %v", err)
		}
	})
}

// TestVersionGetCommandContract checks the text output surfaces the release's
// catalog IAM contract — the mapping 'iam create --version' resolves through —
// and says so explicitly when a release has none.
func TestVersionGetCommandContract(t *testing.T) {
	t.Run("When the version pins a contract it should print name, UID and digest", func(t *testing.T) {
		client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/apis/gcp.managed.openshift.io/v1/versions/5.0.14" {
				t.Errorf("path = %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"Version",
  "metadata":{"name":"5.0.14"},
  "spec":{
    "channelGroups":["stable"],
    "wifConfigTemplateReference":{
      "name":"5.0.0",
      "uid":"template-uid",
      "digest":"sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
    }
  }
}`))
		})

		err, stdout, stderr := executeVersionTestCommand(t, client, "get", "5.0.14")
		if err != nil {
			t.Fatalf("executing command: %v", err)
		}
		if stderr != "" {
			t.Errorf("unexpected stderr: %q", stderr)
		}
		want := "IAM Contract:   5.0.0 (UID template-uid, digest sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef)"
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	})

	t.Run("When the version has no contract it should print the none hint", func(t *testing.T) {
		client := versionTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			writeVersionFixture(t, w, []byte(`{
  "apiVersion":"gcp.managed.openshift.io/v1",
  "kind":"Version",
  "metadata":{"name":"4.16.0"},
  "spec":{"channelGroups":["stable"]}
}`))
		})

		err, stdout, _ := executeVersionTestCommand(t, client, "get", "4.16.0")
		if err != nil {
			t.Fatalf("executing command: %v", err)
		}
		want := "IAM Contract:   none (this release has no catalog IAM contract; 'iam create' requires one)"
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	})
}
