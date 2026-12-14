package services

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/api/option"
)

func TestCheckReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, state, wantErr     string
		disabledAPI              string
		billing                  bool
		projectCode, billingCode int
	}{
		{name: "active project with billing and required APIs", state: "ACTIVE", billing: true},
		{name: "inactive project", state: "DELETE_REQUESTED", billing: true, wantErr: "not ACTIVE"},
		{name: "billing disabled", state: "ACTIVE", wantErr: "billing is not enabled"},
		{name: "project status unreadable", state: "ACTIVE", billing: true, projectCode: 403},
		{name: "billing unreadable", state: "ACTIVE", billing: true, billingCode: 403},
		{name: "required API disabled", state: "ACTIVE", billing: true, disabledAPI: "dns.googleapis.com", wantErr: "dns.googleapis.com"},
		{name: "Service Usage disabled", state: "ACTIVE", billing: true, disabledAPI: "serviceusage.googleapis.com", wantErr: "gcloud services enable serviceusage.googleapis.com --project test-project"},
		{name: "Service Directory disabled", state: "ACTIVE", billing: true, disabledAPI: "servicedirectory.googleapis.com", wantErr: "gcloud services enable servicedirectory.googleapis.com --project test-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			states := allEnabledStates()
			if tc.disabledAPI != "" {
				states[tc.disabledAPI] = "DISABLED"
			}
			serviceHandler := serviceStateHandler(t, states)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("readiness attempted a write: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected write", 405)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.HasSuffix(r.URL.Path, "/billingInfo"):
					if tc.billingCode != 0 {
						w.WriteHeader(tc.billingCode)
						_, _ = w.Write([]byte(`{"error":{"code":403,"message":"denied"}}`))
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]bool{"billingEnabled": tc.billing})
				case strings.HasSuffix(r.URL.Path, "/services:batchGet"):
					serviceHandler(w, r)
				case r.URL.Path == "/v1/projects/test-project":
					if tc.projectCode != 0 {
						w.WriteHeader(tc.projectCode)
						_, _ = w.Write([]byte(`{"error":{"code":403,"message":"denied"}}`))
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"lifecycleState": tc.state})
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			opts := []option.ClientOption{option.WithEndpoint(server.URL), option.WithHTTPClient(server.Client())}
			client, err := NewClient(t.Context(), "test-project", opts...)
			if err != nil {
				t.Fatal(err)
			}
			err = client.CheckReadiness(t.Context(), opts...)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
