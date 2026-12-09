package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam/plan"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/network"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakeVersionClient struct {
	versions *gcpv1.VersionList
	err      error
}

func (f *fakeVersionClient) Get(context.Context, string) (*gcpv1.Version, error) {
	return nil, errors.New("unexpected exact-version lookup")
}

func (f *fakeVersionClient) List(context.Context) (*gcpv1.VersionList, error) {
	return f.versions, f.err
}

func TestValidateMinorVersion(t *testing.T) {
	for _, tt := range []struct {
		name, version, group string
		versions             *gcpv1.VersionList
		err                  error
		wantErr              string
	}{
		{name: "published minor", version: "5.0", group: "stable", versions: &gcpv1.VersionList{Items: []gcpv1.Version{{ObjectMeta: metav1.ObjectMeta{Name: "5.0.14"}, Spec: gcpv1.VersionSpec{ChannelGroups: []string{"stable"}}}}}},
		{name: "candidate minor", version: "5.1", group: "candidate", versions: &gcpv1.VersionList{Items: []gcpv1.Version{{ObjectMeta: metav1.ObjectMeta{Name: "5.1.0-ec.3"}, Spec: gcpv1.VersionSpec{ChannelGroups: []string{"candidate"}}}}}},
		{name: "wrong channel", version: "5.0", group: "stable", versions: &gcpv1.VersionList{Items: []gcpv1.Version{{ObjectMeta: metav1.ObjectMeta{Name: "5.0.14"}, Spec: gcpv1.VersionSpec{ChannelGroups: []string{"fast"}}}}}, wantErr: "not available"},
		{name: "wrong minor", version: "5.0", group: "stable", versions: &gcpv1.VersionList{Items: []gcpv1.Version{{ObjectMeta: metav1.ObjectMeta{Name: "5.1.14"}, Spec: gcpv1.VersionSpec{ChannelGroups: []string{"stable"}}}}}, wantErr: "not supported"},
		{name: "empty catalog", version: "5.0", group: "stable", versions: &gcpv1.VersionList{}, wantErr: "not supported"},
		{name: "catalog unavailable", version: "5.0", group: "stable", err: errors.New("API unavailable"), wantErr: "API unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateVersion(t.Context(), &fakeVersionClient{versions: tt.versions, err: tt.err}, tt.version, tt.group)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error=%v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestCreateVersionPolicy(t *testing.T) {
	for _, tt := range []struct {
		name, environment, version string
		reject                     bool
	}{
		{name: "production minor", environment: "production", version: "5.0"},
		{name: "default rejects patch", version: "5.0.14", reject: true},
		{name: "production rejects patch", environment: "production", version: "5.0.14", reject: true},
		{name: "production rejects prerelease", environment: "prod", version: "5.1.0-ec.3", reject: true},
		{name: "production alias rejects patch", environment: " PRD ", version: "5.0.14", reject: true},
		{name: "production rejects malformed minor", environment: "production", version: "05.0", reject: true},
		{name: "development patch", environment: "dev", version: "5.0.14"},
		{name: "integration prerelease", environment: "integration", version: "5.1.0-ec.3"},
		{name: "CI prerelease", environment: "run.platform-ci", version: "5.1.0-ec.3"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			iamData, err := json.Marshal(validIAMReceipt())
			if err != nil {
				t.Fatal(err)
			}
			iamPath := filepath.Join(dir, "iam.json")
			if err := os.WriteFile(iamPath, iamData, 0600); err != nil {
				t.Fatal(err)
			}
			netPath := filepath.Join(dir, "network.json")
			if err := os.WriteFile(netPath, []byte(`{"networkName":"my-vpc","subnetName":"my-subnet"}`), 0600); err != nil {
				t.Fatal(err)
			}
			posts, reads := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					posts++
					var cluster gcpv1.Cluster
					if err := json.NewDecoder(r.Body).Decode(&cluster); err != nil {
						t.Error(err)
						return
					}
					if cluster.Spec.Release.Version != tt.version {
						t.Errorf("submitted version=%q, want %q", cluster.Spec.Release.Version, tt.version)
					}
					if err := json.NewEncoder(w).Encode(&cluster); err != nil {
						t.Error(err)
					}
					return
				}
				reads++
				var writeErr error
				if strings.HasSuffix(r.URL.Path, "/versions") {
					_, writeErr = w.Write([]byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"VersionList","items":[{"metadata":{"name":"5.0.14"},"spec":{"channelGroups":["stable"]}},{"metadata":{"name":"5.1.0-ec.3"},"spec":{"channelGroups":["stable"]}}]}`))
				} else {
					_, writeErr = w.Write([]byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"Version","spec":{"channelGroups":["stable"]}}`))
				}
				if writeErr != nil {
					t.Error(writeErr)
				}
			}))
			defer server.Close()
			client, err := platformapi.NewClientForTest(server.URL, "my-project")
			if err != nil {
				t.Fatal(err)
			}
			cmd := newCreateCmd()
			cmd.Flags().String("environment", tt.environment, "")
			cmd.Flags().String("project", "my-project", "")
			cmd.Flags().String("region", "us-central1", "")
			ctx := context.WithValue(t.Context(), clientKey, client)
			ctx = context.WithValue(ctx, regionInfoKey, discovery.RegionInfo{OIDCIssuer: "https://oidc.example.com"})
			cmd.SetContext(ctx)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SetArgs([]string{"test-cluster", "--version", tt.version, "--iam-config-file", iamPath, "--network-config-file", netPath})
			err = cmd.Execute()
			if tt.reject {
				if err == nil || !strings.Contains(err.Error(), "must be major.minor") || reads != 0 || posts != 0 {
					t.Fatalf("error=%v, reads=%d, posts=%d", err, reads, posts)
				}
			} else if err != nil || posts != 1 {
				t.Fatalf("error=%v, posts=%d", err, posts)
			}
		})
	}
}

func TestValidateVersion(t *testing.T) {
	t.Run("When version belongs to the channel group it should succeed", func(t *testing.T) {
		versions := &fakeVersionClient{versions: &gcpv1.VersionList{Items: []gcpv1.Version{{
			ObjectMeta: metav1.ObjectMeta{Name: "5.0.13"},
			Spec:       gcpv1.VersionSpec{ChannelGroups: []string{"fast", "stable"}},
		}}}}

		if err := validateVersion(context.Background(), versions, "5.0.13", "stable"); err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
	})

	t.Run("When version does not belong to the channel group it should fail", func(t *testing.T) {
		versions := &fakeVersionClient{versions: &gcpv1.VersionList{Items: []gcpv1.Version{{
			ObjectMeta: metav1.ObjectMeta{Name: "5.0.14"},
			Spec:       gcpv1.VersionSpec{ChannelGroups: []string{"candidate", "fast"}},
		}}}}

		err := validateVersion(context.Background(), versions, "5.0.14", "stable")
		if err == nil || !strings.Contains(err.Error(), `not available in channel group "stable"`) {
			t.Fatalf("expected channel-group validation error, got %v", err)
		}
	})

	t.Run("When channel group is empty it should fail", func(t *testing.T) {
		versions := &fakeVersionClient{versions: &gcpv1.VersionList{Items: []gcpv1.Version{{
			ObjectMeta: metav1.ObjectMeta{Name: "5.0.13"},
			Spec:       gcpv1.VersionSpec{ChannelGroups: []string{"fast", "stable"}},
		}}}}

		err := validateVersion(context.Background(), versions, "5.0.13", "")
		if err == nil || !strings.Contains(err.Error(), `not available in channel group ""`) {
			t.Fatalf("expected empty channel-group validation error, got %v", err)
		}
	})

	t.Run("When version does not exist it should report that it is unsupported", func(t *testing.T) {
		versions := &fakeVersionClient{versions: &gcpv1.VersionList{}}

		err := validateVersion(context.Background(), versions, "5.0.0", "stable")
		if err == nil || err.Error() != `version "5.0.0" is not supported` {
			t.Fatalf("expected unsupported-version error, got %v", err)
		}
	})

	t.Run("When the API request fails it should preserve the cause", func(t *testing.T) {
		versions := &fakeVersionClient{err: errors.New("API unavailable")}

		err := validateVersion(context.Background(), versions, "5.0.13", "stable")
		if err == nil || !strings.Contains(err.Error(), "API unavailable") {
			t.Fatalf("expected API error, got %v", err)
		}
	})
}

func TestValidateVersionLiveErrors(t *testing.T) {
	tests := []struct {
		name string
		code int
		want string
	}{
		{"unauthorized", http.StatusUnauthorized, `validating version "5.0.0": not authenticated`},
		{"forbidden", http.StatusForbidden, `validating version "5.0.0": permission denied`},
		{"catalog not found", http.StatusNotFound, `validating version "5.0.0": not found`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tt.code)
				_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Failure","message":"private diagnostic"}`))
			}))
			t.Cleanup(server.Close)
			client, err := platformapi.NewClientForTest(server.URL, "test-project")
			if err != nil {
				t.Fatal(err)
			}
			if err := validateVersion(context.Background(), client.Versions(), "5.0.0", "stable"); err == nil || err.Error() != tt.want {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidateInfraID(t *testing.T) {
	t.Run("When given a valid infra ID it should return no error", func(t *testing.T) {
		for _, id := range []string{"abc", "my-infra", "a1b2c3", "a-1-b-2"} {
			if err := validateInfraID(id); err != nil {
				t.Errorf("expected %q to be valid, got error: %v", id, err)
			}
		}
	})

	t.Run("When infra ID is exactly max length it should return no error", func(t *testing.T) {
		id := "abcde-fghijk"
		if len(id) != maxInfraIDLength {
			t.Fatalf("test setup: expected length %d, got %d", maxInfraIDLength, len(id))
		}
		if err := validateInfraID(id); err != nil {
			t.Errorf("expected %q to be valid, got error: %v", id, err)
		}
	})

	t.Run("When infra ID exceeds max length it should return error", func(t *testing.T) {
		err := validateInfraID("this-is-too-long-infra-id")
		if err == nil {
			t.Error("expected error for infra ID exceeding max length")
		}
	})

	t.Run("When infra ID starts with a digit it should return error", func(t *testing.T) {
		err := validateInfraID("1abc")
		if err == nil {
			t.Error("expected error for infra ID starting with a digit")
		}
	})

	t.Run("When infra ID ends with a hyphen it should return error", func(t *testing.T) {
		// The platform API's IAM validation rejects a trailing hyphen; the
		// CLI must refuse it before any IAM resource is created.
		err := validateInfraID("prod-")
		if err == nil {
			t.Error("expected error for infra ID ending with a hyphen")
		}
	})

	t.Run("When infra ID contains uppercase letters it should return error", func(t *testing.T) {
		err := validateInfraID("MyInfra")
		if err == nil {
			t.Error("expected error for infra ID with uppercase letters")
		}
	})

	t.Run("When infra ID is empty it should return error", func(t *testing.T) {
		err := validateInfraID("")
		if err == nil {
			t.Error("expected error for empty infra ID")
		}
	})
}

func validIAMReceipt() *iam.Receipt {
	return &iam.Receipt{
		CreateOutput: iam.CreateOutput{
			ProjectID:     "my-project",
			ProjectNumber: "123456789",
			InfraID:       "test-infra",
			WorkloadIdentityPool: iam.WorkloadIdentityConfig{
				PoolID:     "my-pool",
				ProviderID: "my-provider",
			},
			ServiceAccounts: map[string]string{
				"ctrlplane-op":     "ctrlplane@my-project.iam.gserviceaccount.com",
				"nodepool-mgmt":    "nodepool@my-project.iam.gserviceaccount.com",
				"cloud-controller": "cloud-ctrl@my-project.iam.gserviceaccount.com",
				"gcp-pd-csi":       "storage@my-project.iam.gserviceaccount.com",
				"image-registry":   "registry@my-project.iam.gserviceaccount.com",
				"cloud-network":    "network@my-project.iam.gserviceaccount.com",
				// Every catalog-driven receipt carries the ingress-op
				// account: the contract requires all components. Its
				// presence is not the capability signal; --enable-ingress is.
				"ingress-op": "ingress@my-project.iam.gserviceaccount.com",
			},
		},
		Status:          iam.ReceiptComplete,
		Version:         "5.0.0",
		ChannelGroup:    "stable",
		ContractName:    "5.0.0",
		ContractUID:     "11111111-2222-3333-4444-555555555555",
		ContractDigest:  "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		PlanFingerprint: "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210",
		Plan: &plan.Plan{
			WorkerServiceAccount: "123456789-compute@developer.gserviceaccount.com",
		},
	}
}

// writeReceiptFile marshals a receipt to <dir>/iam.json and returns its path.
func writeReceiptFile(t *testing.T, dir string, receipt *iam.Receipt) string {
	t.Helper()
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatalf("marshaling IAM receipt: %v", err)
	}
	path := filepath.Join(dir, "iam.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("writing IAM receipt: %v", err)
	}
	return path
}

// netFile writes a minimal network config to <dir>/net.json and returns its path.
func netFile(t *testing.T, dir string) string {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		"region":      "us-east1",
		"networkName": "net",
		"subnetName":  "sub",
	})
	if err != nil {
		t.Fatalf("marshaling network config: %v", err)
	}
	path := filepath.Join(dir, "net.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatalf("writing network config: %v", err)
	}
	return path
}

func assertErrorMsgContains(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Errorf("expected error containing %q, got %v", substr, err)
	}
}

func TestAssemblePayload(t *testing.T) {
	t.Run("When given valid inputs it should produce a correct cluster object", func(t *testing.T) {
		iamOutput := validIAMReceipt()
		netOutput := &network.CreateOutput{NetworkName: "my-vpc", SubnetName: "my-subnet"}
		opts := buildPayloadOptions{
			clusterName:    "test-cluster",
			infraID:        "test-infra",
			projectID:      "my-project",
			region:         "us-central1",
			endpointAccess: "PublicAndPrivate",
			oidcEndpoint:   "https://oidc.example.com",
			version:        "5.0.0",
			channelGroup:   "candidate",
		}

		cluster, err := assemblePayload(iamOutput, netOutput, opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if cluster.Name != "test-cluster" {
			t.Errorf("expected name 'test-cluster', got %q", cluster.Name)
		}
		if cluster.Kind != "Cluster" {
			t.Errorf("expected kind 'Cluster', got %q", cluster.Kind)
		}
		if cluster.Spec.IssuerURL != "https://oidc.example.com/test-infra" {
			t.Errorf("expected issuerURL 'https://oidc.example.com/test-infra', got %q", cluster.Spec.IssuerURL)
		}
		if cluster.Spec.InfraID != "test-infra" {
			t.Errorf("expected infraID 'test-infra', got %q", cluster.Spec.InfraID)
		}
		if cluster.Spec.Release.Version != "5.0.0" {
			t.Errorf("expected version '5.0.0', got %q", cluster.Spec.Release.Version)
		}
		if cluster.Spec.Release.ChannelGroup != "candidate" {
			t.Errorf("expected channelGroup 'candidate', got %q", cluster.Spec.Release.ChannelGroup)
		}
		if cluster.Spec.Platform.GCP == nil {
			t.Fatal("expected GCP platform to be non-nil")
		}
		if cluster.Spec.Platform.GCP.ProjectID != "my-project" {
			t.Errorf("expected projectID 'my-project', got %q", cluster.Spec.Platform.GCP.ProjectID)
		}
		if cluster.Spec.Platform.GCP.Region != "us-central1" {
			t.Errorf("expected region 'us-central1', got %q", cluster.Spec.Platform.GCP.Region)
		}
		if cluster.Spec.Platform.GCP.Network != "my-vpc" {
			t.Errorf("expected network 'my-vpc', got %q", cluster.Spec.Platform.GCP.Network)
		}
		if cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef == nil {
			t.Fatal("expected serviceAccountsRef to be non-nil")
		}
		if cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.ControlPlaneEmail != "ctrlplane@my-project.iam.gserviceaccount.com" {
			t.Errorf("unexpected controlPlane email: %q", cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.ControlPlaneEmail)
		}
		if cluster.Spec.Platform.GCP.IAM == nil {
			t.Fatal("expected spec.platform.gcp.iam to be non-nil")
		}
		if got := cluster.Spec.Platform.GCP.IAM.WorkerServiceAccount; got != "123456789-compute@developer.gserviceaccount.com" {
			t.Errorf("expected worker service account from the plan, got %q", got)
		}
		if len(cluster.Spec.Platform.GCP.IAM.TemplateApplications) != 1 {
			t.Fatalf("expected exactly one template application, got %d", len(cluster.Spec.Platform.GCP.IAM.TemplateApplications))
		}
		app := cluster.Spec.Platform.GCP.IAM.TemplateApplications[0]
		if app.Name != "5.0.0" || app.UID != "11111111-2222-3333-4444-555555555555" || app.Digest != "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
			t.Errorf("unexpected template application: %+v", app)
		}
	})

	t.Run("When network config is missing networkName it should return error", func(t *testing.T) {
		iamOutput := validIAMReceipt()
		netOutput := &network.CreateOutput{SubnetName: "sub"}
		opts := buildPayloadOptions{clusterName: "cl", infraID: "cl", projectID: "proj", region: "us-east1", endpointAccess: "Private", oidcEndpoint: "https://oidc.test"}
		_, err := assemblePayload(iamOutput, netOutput, opts)
		if err == nil {
			t.Error("expected error for missing networkName")
		}
	})

	t.Run("When IAM config is missing required service account it should return error", func(t *testing.T) {
		iamOutput := validIAMReceipt()
		iamOutput.ServiceAccounts = map[string]string{}
		netOutput := &network.CreateOutput{NetworkName: "net", SubnetName: "sub"}
		opts := buildPayloadOptions{clusterName: "cl", infraID: "cl", projectID: "proj", region: "us-east1", endpointAccess: "Private", oidcEndpoint: "https://oidc.test"}
		_, err := assemblePayload(iamOutput, netOutput, opts)
		if err == nil {
			t.Error("expected error for missing service accounts")
		}
	})
}

func TestBuildPayloadFromConfigs(t *testing.T) {
	t.Run("When given valid config files it should assemble payload", func(t *testing.T) {
		dir := t.TempDir()

		iamConfig := validIAMReceipt()
		iamConfig.InfraID = "my-infra"
		iamFile := filepath.Join(dir, "iam.json")
		iamData, err := json.Marshal(iamConfig)
		if err != nil {
			t.Fatalf("marshaling IAM config: %v", err)
		}
		if err := os.WriteFile(iamFile, iamData, 0644); err != nil {
			t.Fatalf("writing IAM config: %v", err)
		}

		networkConfig := map[string]string{
			"region":      "europe-west1",
			"networkName": "net-1",
			"subnetName":  "sub-1",
		}
		netFile := filepath.Join(dir, "net.json")
		netData, err := json.Marshal(networkConfig)
		if err != nil {
			t.Fatalf("marshaling network config: %v", err)
		}
		if err := os.WriteFile(netFile, netData, 0644); err != nil {
			t.Fatalf("writing network config: %v", err)
		}

		opts := buildPayloadOptions{
			clusterName:    "my-cluster",
			infraID:        "generated-id",
			region:         "us-central1",
			endpointAccess: "PublicAndPrivate",
			oidcEndpoint:   "https://oidc.test",
			version:        "5.0.0",
			channelGroup:   "stable",
		}

		cluster, err := buildPayloadFromConfigs(iamFile, netFile, opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if cluster.Name != "my-cluster" {
			t.Errorf("expected name 'my-cluster', got %q", cluster.Name)
		}
		if cluster.Spec.InfraID != "my-infra" {
			t.Errorf("expected infraID from IAM config 'my-infra' to override generated ID, got %q", cluster.Spec.InfraID)
		}
		if cluster.Spec.Platform.GCP.Region != "europe-west1" {
			t.Errorf("expected region from network config 'europe-west1', got %q", cluster.Spec.Platform.GCP.Region)
		}
	})

	t.Run("When network config projectId differs from IAM config it should return error", func(t *testing.T) {
		dir := t.TempDir()

		iamConfig := validIAMReceipt()
		iamConfig.ProjectID = "project-a"
		iamFile := filepath.Join(dir, "iam.json")
		iamData, _ := json.Marshal(iamConfig)
		os.WriteFile(iamFile, iamData, 0644)

		netConfig := map[string]string{
			"projectId":   "project-b",
			"region":      "us-east1",
			"networkName": "net",
			"subnetName":  "sub",
		}
		netFile := filepath.Join(dir, "net.json")
		netData, _ := json.Marshal(netConfig)
		os.WriteFile(netFile, netData, 0644)

		opts := buildPayloadOptions{
			clusterName:  "cl",
			infraID:      "cl",
			projectID:    "project-a",
			region:       "us-east1",
			oidcEndpoint: "https://oidc.test",
		}

		_, err := buildPayloadFromConfigs(iamFile, netFile, opts)
		if err == nil {
			t.Error("expected error for mismatched project IDs")
		}
	})

	t.Run("When IAM config is a partial receipt it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.Status = iam.ReceiptPartial
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for partial receipt")
		}
		assertErrorMsgContains(t, err, "partial")
		assertErrorMsgContains(t, err, "re-run 'osd iam create")
	})

	t.Run("When --project differs from the IAM receipt it should return error", func(t *testing.T) {
		dir := t.TempDir()
		iamFile := writeReceiptFile(t, dir, validIAMReceipt())

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{
			clusterName:  "cl",
			infraID:      "cl",
			projectID:    "other-project",
			oidcEndpoint: "https://oidc.test",
		})
		if err == nil {
			t.Fatal("expected error for receipt project mismatch")
		}
		assertErrorMsgContains(t, err, "IAM config projectId \"my-project\" does not match --project \"other-project\"")
	})

	t.Run("When --project is absent it should adopt the IAM receipt's project", func(t *testing.T) {
		dir := t.TempDir()
		iamFile := writeReceiptFile(t, dir, validIAMReceipt())

		cluster, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err != nil {
			t.Fatal(err)
		}
		if cluster.Spec.Platform.GCP.ProjectID != "my-project" {
			t.Fatalf("project = %q, want the receipt's my-project", cluster.Spec.Platform.GCP.ProjectID)
		}
	})

	t.Run("When IAM config is a blocked receipt it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.Status = iam.ReceiptBlocked
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for blocked receipt")
		}
		assertErrorMsgContains(t, err, "blocked")
		assertErrorMsgContains(t, err, "re-run 'osd iam create")
	})

	t.Run("When IAM config is a legacy file without status it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.Status = ""
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for legacy IAM config")
		}
		assertErrorMsgContains(t, err, "predates the catalog-driven flow")
	})

	t.Run("When IAM config has an unknown status it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.Status = "finished"
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for unknown receipt status")
		}
		assertErrorMsgContains(t, err, "unknown receipt status")
	})

	t.Run("When IAM config is missing contract pinning it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.ContractUID = ""
		receipt.PlanFingerprint = ""
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for corrupt receipt")
		}
		assertErrorMsgContains(t, err, "missing contract pinning")
	})

	t.Run("When IAM config is missing the rendered plan it should be refused", func(t *testing.T) {
		dir := t.TempDir()
		receipt := validIAMReceipt()
		receipt.Plan = nil
		iamFile := writeReceiptFile(t, dir, receipt)

		_, err := buildPayloadFromConfigs(iamFile, netFile(t, dir), buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"})
		if err == nil {
			t.Fatal("expected error for receipt without plan")
		}
		assertErrorMsgContains(t, err, "missing the rendered plan")
	})

	t.Run("When IAM config file does not exist it should return error", func(t *testing.T) {
		opts := buildPayloadOptions{clusterName: "cl", infraID: "cl", oidcEndpoint: "https://oidc.test"}
		_, err := buildPayloadFromConfigs("/nonexistent/iam.json", "", opts)
		if err == nil {
			t.Error("expected error for missing IAM config file")
		}
	})
}

func TestAssemblePayloadIngress(t *testing.T) {
	const ingressEmail = "ingress@my-project.iam.gserviceaccount.com"

	opts := func() buildPayloadOptions {
		return buildPayloadOptions{
			clusterName:    "test-cluster",
			infraID:        "test-infra",
			projectID:      "my-project",
			region:         "us-central1",
			endpointAccess: "PublicAndPrivate",
			oidcEndpoint:   "https://oidc.example.com",
			version:        "5.0.0",
			channelGroup:   "candidate",
		}
	}
	netOutput := &network.CreateOutput{NetworkName: "my-vpc", SubnetName: "my-subnet"}

	t.Run("When enable-ingress is not passed it should omit ingressEmail even though the receipt carries the account", func(t *testing.T) {
		cluster, err := assemblePayload(validIAMReceipt(), netOutput, opts())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.IngressEmail; got != nil {
			t.Errorf("expected ingressEmail to be nil, got %q", *got)
		}

		data, err := json.Marshal(cluster)
		if err != nil {
			t.Fatalf("marshaling payload: %v", err)
		}
		if strings.Contains(string(data), "ingressEmail") {
			t.Errorf("expected payload to omit ingressEmail, got %s", data)
		}
	})

	t.Run("When enable-ingress is passed it should set ingressEmail", func(t *testing.T) {
		o := opts()
		o.enableIngress = true

		cluster, err := assemblePayload(validIAMReceipt(), netOutput, o)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		ref := cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.IngressEmail
		if ref == nil {
			t.Fatal("expected ingressEmail to be set")
		}
		if *ref != ingressEmail {
			t.Errorf("expected ingressEmail %q, got %q", ingressEmail, *ref)
		}

		data, err := json.Marshal(cluster)
		if err != nil {
			t.Fatalf("marshaling payload: %v", err)
		}
		if !strings.Contains(string(data), `"ingressEmail":"`+ingressEmail+`"`) {
			t.Errorf("expected payload to carry ingressEmail, got %s", data)
		}
	})

	t.Run("When enable-ingress is passed but the receipt has no ingress account it should fail", func(t *testing.T) {
		iamOutput := validIAMReceipt()
		delete(iamOutput.ServiceAccounts, iam.IngressServiceAccountName)
		o := opts()
		o.enableIngress = true

		_, err := assemblePayload(iamOutput, netOutput, o)
		if err == nil || !strings.Contains(err.Error(), iam.IngressServiceAccountName) || !strings.Contains(err.Error(), "iam create") {
			t.Fatalf("expected an actionable ingress service account error, got %v", err)
		}
	})
}

func TestBuildPayloadFromConfigsIngress(t *testing.T) {
	const ingressEmail = "my-infra-ingress-op@my-project.iam.gserviceaccount.com"

	writeConfigs := func(t *testing.T, withIngress bool) (string, string) {
		t.Helper()
		dir := t.TempDir()

		iamConfig := validIAMReceipt()
		iamConfig.InfraID = "my-infra"
		iamConfig.ServiceAccounts[iam.IngressServiceAccountName] = ingressEmail
		if !withIngress {
			delete(iamConfig.ServiceAccounts, iam.IngressServiceAccountName)
		}
		iamData, err := json.Marshal(iamConfig)
		if err != nil {
			t.Fatalf("marshaling IAM config: %v", err)
		}
		iamFile := filepath.Join(dir, "iam.json")
		if err := os.WriteFile(iamFile, iamData, 0644); err != nil {
			t.Fatalf("writing IAM config: %v", err)
		}

		netData, err := json.Marshal(map[string]string{
			"region":      "us-central1",
			"networkName": "net-1",
			"subnetName":  "sub-1",
		})
		if err != nil {
			t.Fatalf("marshaling network config: %v", err)
		}
		netFile := filepath.Join(dir, "net.json")
		if err := os.WriteFile(netFile, netData, 0644); err != nil {
			t.Fatalf("writing network config: %v", err)
		}

		return iamFile, netFile
	}

	opts := buildPayloadOptions{
		clusterName:    "my-cluster",
		infraID:        "generated-id",
		endpointAccess: "PublicAndPrivate",
		oidcEndpoint:   "https://oidc.test",
		version:        "5.0.0",
		channelGroup:   "stable",
	}

	t.Run("When enable-ingress is not passed it should omit ingressEmail even though the receipt carries the account", func(t *testing.T) {
		iamFile, netFile := writeConfigs(t, true)

		cluster, err := buildPayloadFromConfigs(iamFile, netFile, opts)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.IngressEmail; got != nil {
			t.Errorf("expected ingressEmail to be nil, got %q", *got)
		}
	})

	t.Run("When enable-ingress is passed it should set ingressEmail from the receipt", func(t *testing.T) {
		iamFile, netFile := writeConfigs(t, true)
		withFlag := opts
		withFlag.enableIngress = true

		cluster, err := buildPayloadFromConfigs(iamFile, netFile, withFlag)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		ref := cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef.IngressEmail
		if ref == nil {
			t.Fatal("expected ingressEmail to be set from the IAM config")
		}
		if *ref != ingressEmail {
			t.Errorf("expected ingressEmail %q, got %q", ingressEmail, *ref)
		}
	})

	t.Run("When enable-ingress is passed but the IAM config file has no ingress account it should fail", func(t *testing.T) {
		iamFile, netFile := writeConfigs(t, false)
		withFlag := opts
		withFlag.enableIngress = true

		_, err := buildPayloadFromConfigs(iamFile, netFile, withFlag)
		if err == nil || !strings.Contains(err.Error(), iam.IngressServiceAccountName) || !strings.Contains(err.Error(), "iam create") {
			t.Fatalf("expected an actionable ingress service account error, got %v", err)
		}
	})

	t.Run("When enable-ingress is passed and the receipt carries a whitespace-only ingress account it should fail", func(t *testing.T) {
		dir := t.TempDir()
		iamConfig := validIAMReceipt()
		iamConfig.InfraID = "my-infra"
		iamConfig.ServiceAccounts[iam.IngressServiceAccountName] = "   "
		iamData, err := json.Marshal(iamConfig)
		if err != nil {
			t.Fatalf("marshaling IAM config: %v", err)
		}
		iamFile := filepath.Join(dir, "iam.json")
		if err := os.WriteFile(iamFile, iamData, 0644); err != nil {
			t.Fatalf("writing IAM config: %v", err)
		}
		netData, err := json.Marshal(map[string]string{
			"region":      "us-central1",
			"networkName": "net-1",
			"subnetName":  "sub-1",
		})
		if err != nil {
			t.Fatalf("marshaling network config: %v", err)
		}
		netFile := filepath.Join(dir, "net.json")
		if err := os.WriteFile(netFile, netData, 0644); err != nil {
			t.Fatalf("writing network config: %v", err)
		}
		withFlag := opts
		withFlag.enableIngress = true

		_, err = buildPayloadFromConfigs(iamFile, netFile, withFlag)
		if err == nil || !strings.Contains(err.Error(), iam.IngressServiceAccountName) {
			t.Fatalf("expected an ingress service account error, got %v", err)
		}
	})
}

func TestNewCreateCmdEnableIngressFlag(t *testing.T) {
	cmd := newCreateCmd()

	flag := cmd.Flag("enable-ingress")
	if flag == nil {
		t.Fatal("expected enable-ingress flag to be defined")
	}
	if flag.DefValue != "false" {
		t.Errorf("expected enable-ingress to default to false, got %q", flag.DefValue)
	}
}

func TestCreateDryRunWithoutGoogleCredentials(t *testing.T) {
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(t.TempDir(), "no-credentials.json"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/versions") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"gcp.managed.openshift.io/v1","kind":"VersionList","items":[{"metadata":{"name":"5.0.0"},"spec":{"channelGroups":["stable"]}}]}`))
	}))
	defer server.Close()
	client, err := platformapi.NewClientForTest(server.URL, "my-project")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	iamFile, networkFile := filepath.Join(dir, "iam.json"), filepath.Join(dir, "network.json")
	data, err := json.Marshal(validIAMReceipt())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(iamFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(networkFile, []byte(`{"projectId":"my-project","region":"us-east1","networkName":"my-vpc","subnetName":"my-subnet"}`), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := newCreateCmd()
	cmd.Flags().String("project", "my-project", "")
	cmd.Flags().String("region", "us-east1", "")
	ctx := context.WithValue(t.Context(), clientKey, client)
	cmd.SetContext(context.WithValue(ctx, regionInfoKey, discovery.RegionInfo{OIDCIssuer: "https://oidc.example.test"}))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"test-cluster", "--iam-config-file", iamFile, "--network-config-file", networkFile, "--version", "5.0", "--dry-run"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(out.String(), "\n")
	if !ok || !strings.Contains(out.String(), "would POST") {
		t.Fatalf("missing preview: %s", out.String())
	}
	var cluster gcpv1.Cluster
	if err := json.Unmarshal([]byte(body), &cluster); err != nil || cluster.Name != "test-cluster" || cluster.Spec.Release.Version != "5.0" {
		t.Fatalf("invalid preview: %s %v", body, err)
	}
}
