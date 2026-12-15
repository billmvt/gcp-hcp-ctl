package network

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/internal/access"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestDestroyOptionsValidateInputs(t *testing.T) {
	tests := []struct {
		name          string
		opts          *DestroyOptions
		expectedError string
	}{
		{
			name: "When all required fields are provided it should pass validation",
			opts: &DestroyOptions{
				InfraID:   "test-infra",
				ProjectID: "test-project",
				Region:    "us-central1",
			},
		},
		{
			name: "When infra-id is missing it should return error",
			opts: &DestroyOptions{
				InfraID:   "",
				ProjectID: "test-project",
				Region:    "us-central1",
			},
			expectedError: "infra-id is required",
		},
		{
			name: "When project is missing it should return error",
			opts: &DestroyOptions{
				InfraID:   "test-infra",
				ProjectID: "",
				Region:    "us-central1",
			},
			expectedError: "project is required",
		},
		{
			name: "When region is missing it should return error",
			opts: &DestroyOptions{
				InfraID:   "test-infra",
				ProjectID: "test-project",
				Region:    "",
			},
			expectedError: "region is required",
		},
		{
			name: "When all fields are missing it should return infra-id error first",
			opts: &DestroyOptions{
				InfraID:   "",
				ProjectID: "",
				Region:    "",
			},
			expectedError: "infra-id is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.ValidateInputs()

			if tt.expectedError != "" {
				if err == nil {
					t.Errorf("expected error containing %q, got nil", tt.expectedError)
					return
				}
				if !strings.Contains(err.Error(), tt.expectedError) {
					t.Errorf("expected error containing %q, got %q", tt.expectedError, err.Error())
				}
			} else {
				if err != nil {
					t.Errorf("expected no error, got %v", err)
				}
			}
		})
	}
}

func TestNewDestroyCommand(t *testing.T) {
	cmd := NewDestroyCommand(&config.Config{})

	t.Run("When command is created it should have correct use string", func(t *testing.T) {
		if cmd == nil {
			t.Fatal("expected command to be non-nil")
		}
		if cmd.Use != "destroy <infra-id>" {
			t.Errorf("expected Use to be %q, got %q", "destroy <infra-id>", cmd.Use)
		}
	})

	t.Run("When command is created it should have yes flag", func(t *testing.T) {
		if cmd.Flag("yes") == nil {
			t.Error("expected yes flag to be defined")
		}
	})

	t.Run("When command is created it should have skip-cluster-check flag", func(t *testing.T) {
		if cmd.Flag("skip-cluster-check") == nil {
			t.Error("expected skip-cluster-check flag to be defined")
		}
	})
}

type fakeRegionResolver struct{}

func (fakeRegionResolver) Region(context.Context, *config.Config) (discovery.RegionInfo, error) {
	return discovery.RegionInfo{}, nil
}

// TestDestroyRefusesWhileClusterExists checks the cluster check runs before
// the prompt and before any network change, even with --yes.
func TestDestroyRefusesWhileClusterExists(t *testing.T) {
	list := gcpv1.ClusterList{Items: []gcpv1.Cluster{{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}}}
	list.Items[0].Spec.InfraID = "abc"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(list); err != nil {
			t.Errorf("encoding cluster list: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	client, err := platformapi.NewClientForTest(server.URL, "test-project")
	if err != nil {
		t.Fatal(err)
	}

	cmd := newDestroyCommand(&config.Config{}, fakeRegionResolver{})
	// --project and --region are root persistent flags in production.
	cmd.Flags().String("project", "", "GCP project ID")
	cmd.Flags().String("region", "", "GCP region")
	cmd.SetContext(access.WithClient(t.Context(), client))
	cmd.SetArgs([]string{"abc", "--project", "test-project", "--region", "us-central1", "--yes"})
	cmd.SetOut(&strings.Builder{})
	cmd.SetErr(&strings.Builder{})

	err = cmd.Execute()
	if err == nil {
		t.Fatal("expected a refusal")
	}
	if !strings.Contains(err.Error(), "cluster demo (infra ID abc) still exists") {
		t.Errorf("error %q does not name the cluster", err)
	}
}

func TestNewNetworkCmd(t *testing.T) {
	cmd := NewNetworkCmd(&config.Config{})

	if cmd == nil {
		t.Fatal("expected command to be non-nil")
	}

	if cmd.Use != "network" {
		t.Errorf("expected Use to be %q, got %q", "network", cmd.Use)
	}

	if len(cmd.Commands()) != 2 {
		t.Errorf("expected 2 subcommands, got %d", len(cmd.Commands()))
	}
}
