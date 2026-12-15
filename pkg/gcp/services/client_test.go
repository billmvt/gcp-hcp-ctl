package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

// newTestClient returns a Client pointed at a fake Service Usage API served by
// handler, along with a cleanup function.
func newTestClient(t *testing.T, projectID string, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	client, err := NewClient(context.Background(), projectID,
		option.WithEndpoint(server.URL),
		option.WithHTTPClient(server.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return client
}

// serviceStateHandler serves the Services.BatchGet endpoint, returning the
// state configured for each requested service name. Services in omit are
// left out of the response entirely.
func serviceStateHandler(t *testing.T, states map[string]string, omit ...string) http.HandlerFunc {
	t.Helper()
	omitted := make(map[string]bool, len(omit))
	for _, name := range omit {
		omitted[name] = true
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/services:batchGet") {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		type serviceState struct {
			Name  string `json:"name"`
			State string `json:"state"`
		}
		var services []serviceState
		for _, name := range r.URL.Query()["names"] {
			short := strings.TrimPrefix(name, "projects/test-project/services/")
			if omitted[short] {
				continue
			}
			state, ok := states[short]
			if !ok {
				t.Errorf("unexpected service requested: %s", short)
				continue
			}
			// The real API returns resource names keyed by the project number,
			// not the project ID used in the request.
			services = append(services, serviceState{Name: "projects/12345/services/" + short, State: state})
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string][]serviceState{"services": services}); err != nil {
			t.Errorf("encoding response: %v", err)
		}
	}
}

// allEnabledStates returns every required service marked ENABLED.
func allEnabledStates() map[string]string {
	states := map[string]string{"storage.googleapis.com": "ENABLED"}
	for _, name := range RequiredServices {
		states[name] = "ENABLED"
	}
	return states
}

func TestCheckRequiredEnabledAllEnabled(t *testing.T) {
	client := newTestClient(t, "test-project", serviceStateHandler(t, allEnabledStates()))

	if err := client.CheckRequiredEnabled(context.Background()); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
}

// TestRequiredServicesPinned pins the shared list: every entry is a service
// whose disablement demonstrably breaks the platform. IAM and Resource Manager
// are tested by their API calls rather than their Service Usage flags.
func TestRequiredServicesPinned(t *testing.T) {
	want := []string{
		"iamcredentials.googleapis.com",
		"compute.googleapis.com",
		"dns.googleapis.com",
		"networkservices.googleapis.com",
		"networkmanagement.googleapis.com",
		"serviceusage.googleapis.com",
		"servicedirectory.googleapis.com",
	}
	if len(RequiredServices) != len(want) {
		t.Fatalf("RequiredServices has %d entries, want %d: %v", len(RequiredServices), len(want), RequiredServices)
	}
	for i, name := range want {
		if RequiredServices[i] != name {
			t.Errorf("RequiredServices[%d] = %q, want %q", i, RequiredServices[i], name)
		}
	}
}

func TestCheckRequiredEnabledDisabledService(t *testing.T) {
	for _, disabled := range []string{
		"iamcredentials.googleapis.com",
		"serviceusage.googleapis.com",
		"servicedirectory.googleapis.com",
	} {
		t.Run(disabled, func(t *testing.T) {
			states := allEnabledStates()
			states[disabled] = "DISABLED"
			client := newTestClient(t, "test-project", serviceStateHandler(t, states))

			err := client.CheckRequiredEnabled(context.Background())
			if err == nil {
				t.Fatal("expected an error for a disabled service")
			}
			for _, want := range []string{
				disabled,
				"gcloud services enable " + disabled + " --project test-project",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
			for _, name := range RequiredServices {
				if name == disabled {
					continue
				}
				if strings.Contains(err.Error(), name) {
					t.Errorf("error should not list the enabled service %q: %q", name, err.Error())
				}
			}
		})
	}
}

// TestCheckRequiredEnabledAggregates verifies that every disabled service is
// reported in one failure, not one at a time.
func TestCheckRequiredEnabledAggregates(t *testing.T) {
	states := allEnabledStates()
	states["dns.googleapis.com"] = "DISABLED"
	states["compute.googleapis.com"] = "DISABLED"
	client := newTestClient(t, "test-project", serviceStateHandler(t, states))

	err := client.CheckRequiredEnabled(context.Background())
	if err == nil {
		t.Fatal("expected an error for disabled services")
	}
	for _, want := range []string{"compute.googleapis.com", "dns.googleapis.com"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
}

// TestCheckRequiredEnabledMissingFromResponse treats a service absent from
// the BatchGet response as not enabled.
func TestCheckRequiredEnabledMissingFromResponse(t *testing.T) {
	client := newTestClient(t, "test-project", serviceStateHandler(t, allEnabledStates(), "dns.googleapis.com"))

	err := client.CheckRequiredEnabled(context.Background())
	if err == nil {
		t.Fatal("expected an error for a service missing from the response")
	}
	if !strings.Contains(err.Error(), "dns.googleapis.com") {
		t.Errorf("error %q does not contain dns.googleapis.com", err.Error())
	}
}

func TestCheckRequiredEnabledAPIError(t *testing.T) {
	client := newTestClient(t, "test-project", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		if err := json.NewEncoder(w).Encode(&googleapi.Error{Code: 403, Message: "SERVICE_DISABLED"}); err != nil {
			t.Errorf("encoding response: %v", err)
		}
	})

	err := client.CheckRequiredEnabled(context.Background())
	if err == nil {
		t.Fatal("expected an error when the Service Usage API call fails")
	}
	for _, want := range []string{"permission denied", "checking service enablement"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err.Error(), want)
		}
	}
}

func TestNewClientRequiresProject(t *testing.T) {
	if _, err := NewClient(context.Background(), ""); err == nil {
		t.Fatal("expected an error for an empty projectID")
	}
}

func TestWrapAuthError(t *testing.T) {
	tests := []struct {
		name         string
		err          error
		wantContains string
	}{
		{
			name:         "missing credentials",
			err:          errors.New("could not find default credentials"),
			wantContains: "gcloud auth application-default login",
		},
		{
			name:         "googleapi 403",
			err:          &googleapi.Error{Code: 403, Message: "forbidden"},
			wantContains: "permission denied",
		},
		{
			name:         "other errors are wrapped",
			err:          fmt.Errorf("connection reset"),
			wantContains: "connection reset",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wrapAuthError("checking services", tt.err)
			if !strings.Contains(got.Error(), tt.wantContains) {
				t.Errorf("error %q does not contain %q", got.Error(), tt.wantContains)
			}
		})
	}
}
