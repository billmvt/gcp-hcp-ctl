package services

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/api/cloudresourcemanager/v1"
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

func TestCheckReadinessServiceUsageError(t *testing.T) {
	for _, tc := range []struct {
		name, reason, service, consumer string
		projectNumber                   int64
		wantFail                        bool
	}{
		{name: "target project ID", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/test-project", projectNumber: 12345, wantFail: true},
		{name: "target project number", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/12345", projectNumber: 12345, wantFail: true},
		{name: "target project ID without number", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/test-project", wantFail: true},
		{name: "different project ID", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/other-project", projectNumber: 12345},
		{name: "different project number", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/98765", projectNumber: 12345},
		{name: "missing consumer", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", projectNumber: 12345},
		{name: "unresolved project number", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/12345"},
		{name: "zero project number", reason: "SERVICE_DISABLED", service: "serviceusage.googleapis.com", consumer: "projects/0"},
		{name: "different service", reason: "SERVICE_DISABLED", service: "compute.googleapis.com", consumer: "projects/test-project", projectNumber: 12345},
		{name: "different reason", reason: "IAM_PERMISSION_DENIED", service: "serviceusage.googleapis.com", consumer: "projects/test-project", projectNumber: 12345},
		{name: "unstructured error", projectNumber: 12345},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("readiness attempted a write: %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected write", http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/projects/test-project":
					_ = json.NewEncoder(w).Encode(&cloudresourcemanager.Project{LifecycleState: "ACTIVE", ProjectNumber: tc.projectNumber})
				case "/v1/projects/test-project/billingInfo":
					_ = json.NewEncoder(w).Encode(map[string]bool{"billingEnabled": true})
				case "/v1/projects/test-project/services:batchGet":
					w.WriteHeader(http.StatusForbidden)
					body := map[string]any{"code": http.StatusForbidden, "message": "SERVICE_DISABLED"}
					if tc.reason != "" {
						body["details"] = []any{map[string]any{
							"@type": "type.googleapis.com/google.rpc.ErrorInfo", "reason": tc.reason,
							"metadata": map[string]string{"service": tc.service, "consumer": tc.consumer},
						}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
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
			report, err := client.CheckReadinessReport(t.Context(), opts...)
			if err != nil {
				t.Fatal(err)
			}
			if report.ServiceLookupSucceeded || report.Project.Status != "OK" || report.Billing.Status != "OK" {
				t.Fatalf("unexpected readiness results: %+v", report)
			}
			if err := report.Err(); (err != nil) != tc.wantFail {
				t.Fatalf("readiness error = %v, want failure = %v", err, tc.wantFail)
			}
			wantFix := ""
			if tc.wantFail {
				wantFix = "gcloud services enable serviceusage.googleapis.com --project test-project"
				if !strings.Contains(report.Err().Error(), "gcloud services enable serviceusage.googleapis.com --project ") {
					t.Fatalf("readiness error omitted remediation: %v", report.Err())
				}
			}
			if got := report.ServicesFix(); got != wantFix {
				t.Fatalf("service fix = %q, want %q", got, wantFix)
			}
			if len(report.Services) != len(RequiredServices) || len(report.OptionalServices) != 1 {
				t.Fatalf("missing service results: %+v", report)
			}
			for _, check := range append(report.Services, report.OptionalServices...) {
				if tc.wantFail && check.Name == "serviceusage.googleapis.com" {
					if check.Status != "FAIL" || check.Passed || check.State != "DISABLED" || check.Fix != wantFix {
						t.Fatalf("Service Usage was not marked disabled: %+v", check)
					}
				} else if check.Status != "WARN" || !check.Passed || check.State != "" || check.Fix != "" {
					t.Fatalf("unverified service should remain a warning: %+v", check)
				}
				if check.Error == nil || check.Error.Reason != tc.reason || check.Error.Consumer != tc.consumer {
					t.Fatalf("structured error details were lost: %+v", check)
				}
			}
		})
	}
}
