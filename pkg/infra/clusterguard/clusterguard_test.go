package clusterguard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/internal/access"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeLister struct {
	list         *gcpv1.ClusterList
	err          error
	namespaceErr error
	listedIn     string
}

func (f *fakeLister) List(_ context.Context, namespace string) (*gcpv1.ClusterList, error) {
	f.listedIn = namespace
	if f.err != nil {
		return nil, f.err
	}
	return f.list, nil
}

func (f *fakeLister) Namespace(projectID string) (string, error) {
	return projectID, f.namespaceErr
}

type fakeResolver struct {
	info  discovery.RegionInfo
	err   error
	calls int
}

func (r *fakeResolver) Region(context.Context, *config.Config) (discovery.RegionInfo, error) {
	r.calls++
	return r.info, r.err
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func cluster(name, infraID string, deleting bool, conditions ...metav1.Condition) gcpv1.Cluster {
	c := gcpv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: name}}
	c.Spec.InfraID = infraID
	c.Status.Conditions = conditions
	if deleting {
		ts := metav1.NewTime(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
		c.DeletionTimestamp = &ts
	}
	return c
}

func matchABC(c *gcpv1.Cluster) bool { return MatchInfraID(c, "abc") }

func TestCheck(t *testing.T) {
	tests := []struct {
		name      string
		lister    *fakeLister
		wantInUse bool
		wantErr   []string
	}{
		{
			name:   "When the project has no clusters it should pass",
			lister: &fakeLister{list: &gcpv1.ClusterList{}},
		},
		{
			name:   "When only other installations' clusters exist it should pass",
			lister: &fakeLister{list: &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("other", "abc-def", false)}}},
		},
		{
			name:      "When a live cluster uses the infra ID it should refuse",
			lister:    &fakeLister{list: &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("other", "xyz", false), cluster("demo", "abc", false)}}},
			wantInUse: true,
			wantErr:   []string{"cluster demo (infra ID abc) still exists", "osd cluster delete demo --confirm", "osd cluster get demo"},
		},
		{
			name: "When a deleting cluster uses the infra ID it should refuse with its progress",
			lister: &fakeLister{list: &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", true, metav1.Condition{
				Type: "DeletionProgressing", Status: metav1.ConditionTrue, Reason: "DeletionInProgress", Message: "2 of 6 resources still being deleted",
			})}}},
			wantInUse: true,
			wantErr:   []string{"cluster demo (infra ID abc) is still being deleted (requested 2026-01-02T03:04:05Z): 2 of 6 resources still being deleted", "osd cluster get demo"},
		},
		{
			name: "When a deleting cluster has no progress message it should show the reason",
			lister: &fakeLister{list: &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", true, metav1.Condition{
				Type: "DeletionProgressing", Status: metav1.ConditionTrue, Reason: "DeletionBlocked",
			})}}},
			wantInUse: true,
			wantErr:   []string{"is still being deleted (requested 2026-01-02T03:04:05Z): DeletionBlocked"},
		},
		{
			name:      "When a deleting cluster has no conditions it should still refuse",
			lister:    &fakeLister{list: &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", true)}}},
			wantInUse: true,
			wantErr:   []string{"is still being deleted (requested 2026-01-02T03:04:05Z)\n"},
		},
		{
			name:    "When the list fails it should return the error",
			lister:  &fakeLister{err: errors.New("forbidden")},
			wantErr: []string{"listing clusters in project test-project: forbidden"},
		},
		{
			name:    "When the namespace cannot be derived it should return the error",
			lister:  &fakeLister{namespaceErr: errors.New("no namespace")},
			wantErr: []string{"no namespace"},
		},
		{
			name:    "When the list is partial it should fail rather than miss a cluster",
			lister:  &fakeLister{list: &gcpv1.ClusterList{ListMeta: metav1.ListMeta{Continue: "next"}}},
			wantErr: []string{"partial list"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Check(t.Context(), tt.lister, "test-project", matchABC)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("expected no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error")
			}
			var inUse *InUseError
			if got := errors.As(err, &inUse); got != tt.wantInUse {
				t.Fatalf("InUseError = %v, want %v (error: %v)", got, tt.wantInUse, err)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}

	t.Run("When listing it should use the project's namespace", func(t *testing.T) {
		lister := &fakeLister{list: &gcpv1.ClusterList{}}
		if err := Check(t.Context(), lister, "test-project", matchABC); err != nil {
			t.Fatal(err)
		}
		if lister.listedIn != "test-project" {
			t.Errorf("listed in %q, want test-project", lister.listedIn)
		}
	})
}

// clustersServer serves a cluster list (or an error status) for every request.
func clustersServer(t *testing.T, code int, list *gcpv1.ClusterList) *platformapi.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if list != nil {
			if err := json.NewEncoder(w).Encode(list); err != nil {
				t.Errorf("encoding cluster list: %v", err)
			}
			return
		}
		if _, err := w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403}`)); err != nil {
			t.Errorf("writing status response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := platformapi.NewClientForTest(server.URL, "test-project")
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func guardCommand(t *testing.T, client *platformapi.Client) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "destroy"}
	ctx := t.Context()
	if client != nil {
		ctx = access.WithClient(ctx, client)
	}
	cmd.SetContext(ctx)
	return cmd
}

func TestEnsure(t *testing.T) {
	t.Run("When skipped it should warn and not check", func(t *testing.T) {
		resolver := &fakeResolver{err: errors.New("unreachable")}
		guard := &Guard{Effective: &config.Config{}, Resolver: resolver, Resources: "IAM"}
		var errOut bytes.Buffer
		if err := guard.Ensure(guardCommand(t, nil), "test-project", "abc", true, &errOut); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if resolver.calls != 0 {
			t.Errorf("resolver called %d times, want 0", resolver.calls)
		}
		for _, want := range []string{"Warning: --skip-cluster-check", "infra ID abc", "IAM"} {
			if !strings.Contains(errOut.String(), want) {
				t.Errorf("warning %q does not contain %q", errOut.String(), want)
			}
		}
	})

	t.Run("When skipped and the warning cannot be written it should refuse", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, nil), "test-project", "abc", true, failingWriter{})
		if err == nil || !strings.Contains(err.Error(), "writing the --skip-cluster-check warning") {
			t.Fatalf("expected a refusal naming the failed warning, got %v", err)
		}
	})

	t.Run("When no endpoint resolves it should refuse", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, nil), "test-project", "abc", false, &bytes.Buffer{})
		if err == nil {
			t.Fatal("expected a refusal")
		}
		for _, want := range []string{"cannot confirm that no cluster still uses infra ID abc", "no platform API endpoint available", "--skip-cluster-check"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	})

	t.Run("When discovery fails it should refuse", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{err: errors.New("manifest unavailable")}, Resources: "network"}
		err := guard.Ensure(guardCommand(t, nil), "test-project", "abc", false, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "manifest unavailable") || !strings.Contains(err.Error(), "needs this network") {
			t.Fatalf("expected a refusal naming the discovery failure, got %v", err)
		}
	})

	t.Run("When a cluster uses the infra ID it should pin the suggested commands to the checked target", func(t *testing.T) {
		list := &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", false)}}
		guard := &Guard{Effective: &config.Config{Environment: "integration", Region: "us-central1"}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, list)), "test-project", "abc", false, &bytes.Buffer{})
		for _, want := range []string{
			"'osd cluster delete demo --confirm --project test-project --env integration --region us-central1'",
			"'osd cluster get demo --project test-project --env integration --region us-central1'",
		} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error %v does not contain %q", err, want)
			}
		}
	})

	t.Run("When a deleting cluster is found through an explicit endpoint it should tell the user to reuse it", func(t *testing.T) {
		list := &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", true)}}
		guard := &Guard{Effective: &config.Config{APIEndpoint: "https://platform.example.test"}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, list)), "test-project", "abc", false, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "'osd cluster get demo --project test-project' reports the cluster is not found, using the same platform API endpoint as this command") {
			t.Fatalf("error %v should pin the project and point at the same endpoint", err)
		}
		if strings.Contains(err.Error(), "platform.example.test") {
			t.Errorf("error %v must not print the endpoint", err)
		}
	})

	t.Run("When the platform API refuses the list it should refuse", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusForbidden, nil)), "test-project", "abc", false, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "cannot confirm") {
			t.Fatalf("expected a fail-closed refusal, got %v", err)
		}
	})

	t.Run("When a cluster uses the infra ID it should refuse with the cluster", func(t *testing.T) {
		list := &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("demo", "abc", true)}}
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, list)), "test-project", "abc", false, &bytes.Buffer{})
		var inUse *InUseError
		if !errors.As(err, &inUse) {
			t.Fatalf("expected an InUseError, got %v", err)
		}
		if strings.Contains(err.Error(), "cannot confirm") {
			t.Errorf("an in-use refusal must not read as a failed check: %v", err)
		}
	})

	t.Run("When a custom matcher matches it should refuse naming the cluster's network", func(t *testing.T) {
		c := cluster("demo", "beta", false)
		c.Spec.Platform.GCP = &gcpv1.GCPClusterPlatform{Network: "alpha-network"}
		list := &gcpv1.ClusterList{Items: []gcpv1.Cluster{c}}
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "network",
			Match: func(c *gcpv1.Cluster, infraID string) bool { return c.Spec.Platform.GCP.Network == infraID+"-network" }}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, list)), "test-project", "alpha", false, &bytes.Buffer{})
		var inUse *InUseError
		if !errors.As(err, &inUse) || !strings.Contains(err.Error(), "cluster demo (infra ID beta, network alpha-network) still exists") {
			t.Fatalf("expected an InUseError naming the network, got %v", err)
		}
	})

	t.Run("When no cluster uses the infra ID it should pass and name the checked region", func(t *testing.T) {
		list := &gcpv1.ClusterList{Items: []gcpv1.Cluster{cluster("other", "xyz", false)}}
		guard := &Guard{Effective: &config.Config{Environment: "production", Region: "us-east1"}, Resolver: &fakeResolver{}, Resources: "IAM"}
		var errOut bytes.Buffer
		if err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, list)), "test-project", "abc", false, &errOut); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		for _, want := range []string{"No cluster using infra ID abc found in project test-project (checked production/us-east1)", "Only that region is checked"} {
			if !strings.Contains(errOut.String(), want) {
				t.Errorf("output %q does not contain %q", errOut.String(), want)
			}
		}
	})

	t.Run("When the endpoint is explicit it should name it without printing it", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{APIEndpoint: "https://platform.example.test"}, Resolver: &fakeResolver{}, Resources: "IAM"}
		var errOut bytes.Buffer
		if err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, &gcpv1.ClusterList{})), "test-project", "abc", false, &errOut); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if !strings.Contains(errOut.String(), "(checked the configured platform API endpoint)") || strings.Contains(errOut.String(), "platform.example.test") {
			t.Errorf("output %q should name the explicit endpoint without its host", errOut.String())
		}
	})

	t.Run("When the check result cannot be written it should refuse", func(t *testing.T) {
		guard := &Guard{Effective: &config.Config{}, Resolver: &fakeResolver{}, Resources: "IAM"}
		err := guard.Ensure(guardCommand(t, clustersServer(t, http.StatusOK, &gcpv1.ClusterList{})), "test-project", "abc", false, failingWriter{})
		if err == nil || !strings.Contains(err.Error(), "writing the cluster check result") {
			t.Fatalf("expected a refusal naming the failed write, got %v", err)
		}
	})
}

func TestNewTarget(t *testing.T) {
	tests := []struct {
		name                string
		environment, region string
		explicit            bool
		wantFlags           string
		wantNote            bool
	}{
		{"When discovery used the default environment it should pin project and region", "production", "us-east1", false, "--project p --region us-east1", false},
		{"When discovery used a production alias it should leave the environment out", "prd", "us-east1", false, "--project p --region us-east1", false},
		{"When discovery used another environment it should pin it too", "integration", "us-central1", false, "--project p --env integration --region us-central1", false},
		{"When the endpoint was explicit it should pin the project and ask to reuse the endpoint", "", "", true, "--project p", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := NewTarget("p", tt.environment, tt.region, tt.explicit)
			if target.Flags != tt.wantFlags {
				t.Errorf("flags = %q, want %q", target.Flags, tt.wantFlags)
			}
			if (target.Note() != "") != tt.wantNote {
				t.Errorf("note = %q, want note: %v", target.Note(), tt.wantNote)
			}
			if got := target.Command("osd cluster get demo"); got != "osd cluster get demo "+tt.wantFlags {
				t.Errorf("command = %q", got)
			}
		})
	}
}
