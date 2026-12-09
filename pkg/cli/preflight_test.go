package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/dns"
	gcpiam "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/networking"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/services"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam/plan"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/network"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/wifconfigtemplate"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"google.golang.org/api/cloudresourcemanager/v1"
	"google.golang.org/api/compute/v1"
	iamv1 "google.golang.org/api/iam/v1"
	"google.golang.org/api/option"
	"sigs.k8s.io/yaml"
)

func TestPreflightValidationThroughRoot(t *testing.T) {
	for _, tc := range []struct {
		name, config, iam, network, wantErr string
		args                                []string
	}{
		{name: "project required", wantErr: "project is required"},
		{name: "project-only skips endpoint discovery", config: "project: test-project\nenvironment: invalid environment\n", wantErr: "no-credentials.json"},
		{name: "both files required", config: "project: test-project\n", args: []string{"--iam-config-file", "iam.json"}, wantErr: "pass both"},
		{name: "ingress requires infrastructure files", config: "project: test-project\n", args: []string{"--enable-ingress"}, wantErr: "--enable-ingress requires"},
		{name: "IAM file required with network file", config: "project: test-project\n", args: []string{"--network-config-file", "network.json"}, wantErr: "pass both"},
		{name: "region required", config: "project: test-project\n", args: []string{"--iam-config-file", "iam.json", "--network-config-file", "network.json"}, wantErr: "region is required"},
		{name: "malformed IAM", config: "project: test-project\nregion: us-central1\n", iam: "{", args: []string{"--iam-config-file", "iam.json", "--network-config-file", "network.json"}, wantErr: "parsing IAM config"},
		{name: "partial IAM receipt rejected by shared loader", config: "project: test-project\nregion: us-central1\n", iam: `{"status":"partial"}`, args: []string{"--iam-config-file", "iam.json", "--network-config-file", "network.json"}, wantErr: "partial receipt"},
		{name: "legacy IAM rejected by shared loader", config: "project: test-project\nregion: us-central1\n", iam: `{}`, args: []string{"--iam-config-file", "iam.json", "--network-config-file", "network.json"}, wantErr: "not a receipt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"OSD_PROJECT", "OSD_REGION", "OSD_ENVIRONMENT", "OSD_API_ENDPOINT", "OSD_OIDC_ENDPOINT", "OSD_VERBOSITY", "GCPHCPCTL_PROJECT", "GCPHCPCTL_REGION", "GCPHCPCTL_ENVIRONMENT", "GCPHCPCTL_API_ENDPOINT", "GCPHCPCTL_OIDC_ENDPOINT", "GCPHCPCTL_VERBOSITY"} {
				t.Setenv(name, "")
			}
			dir := t.TempDir()
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(dir, "no-credentials.json"))
			configPath := filepath.Join(dir, "config.yaml")
			if err := os.WriteFile(configPath, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{"iam.json": tc.iam, "network.json": tc.network} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"preflight", "--config", configPath}
			if len(tc.args) != 0 {
				args = append(args, "--api-endpoint", "https://api.example.test", "--oidc-endpoint", "https://oidc.example.test")
			}
			for _, arg := range tc.args {
				if arg == "iam.json" || arg == "network.json" {
					arg = filepath.Join(dir, arg)
				}
				args = append(args, arg)
			}
			root := newRootCmd()
			var out, stderr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&stderr)
			root.SetArgs(args)
			if err := root.Execute(); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
			if out.Len() != 0 {
				t.Fatalf("invalid inputs printed a result: %s", out.String())
			}
			for name, content := range map[string]string{"iam.json": tc.iam, "network.json": tc.network} {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(data) != content {
					t.Fatalf("input file %s changed: %q %v", name, data, err)
				}
			}
		})
	}
}

func preflightFixture(t *testing.T, failIAM bool) (preflightClients, *iam.Receipt, *network.CreateOutput, *atomic.Bool) {
	t.Helper()
	data, err := os.ReadFile("../wifconfigtemplate/testdata/wifconfigtemplate-baseline-golden.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var template gcpv1.WIFConfigTemplate
	if err := yaml.UnmarshalStrict(data, &template); err != nil {
		t.Fatal(err)
	}
	verified := true
	template.Spec.Verified = &verified
	template.UID = "template-uid"
	digest, err := wifconfigtemplate.Digest(template.Spec)
	if err != nil {
		t.Fatal(err)
	}
	ref := gcpv1.WIFConfigTemplateReference{Name: template.Name, UID: string(template.UID), Digest: digest}
	rendered, err := plan.Build(template.Spec, plan.Input{
		ProjectID: "test-project", ProjectNumber: "123456789", InfraID: "preflight",
		WorkerServiceAccount: "123456789-compute@developer.gserviceaccount.com",
		OIDCIssuerURL:        "https://oidc.example.test/preflight", SourceReference: ref,
	})
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := rendered.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	receipt := &iam.Receipt{
		CreateOutput: iam.CreateOutput{
			ProjectID: rendered.ProjectID, ProjectNumber: rendered.ProjectNumber, InfraID: rendered.InfraID,
			WorkloadIdentityPool: iam.WorkloadIdentityConfig{PoolID: rendered.WorkloadIdentityPool, ProviderID: rendered.WorkloadIdentityProvider.ID},
			ServiceAccounts:      map[string]string{},
		},
		Status: iam.ReceiptComplete, ContractName: ref.Name, ContractUID: string(ref.UID), ContractDigest: ref.Digest,
		Plan: rendered, PlanFingerprint: fingerprint,
	}
	selfLink := "https://www.googleapis.com/compute/v1/projects/test-project/global/networks/customer-vpc"
	networkPath := "/projects/test-project/global/networks/customer-vpc"
	responses := map[string]any{
		"/v1/projects/test-project":                                             &cloudresourcemanager.Project{ProjectNumber: 123456789, LifecycleState: "ACTIVE"},
		"/v1/projects/test-project/billingInfo":                                 map[string]bool{"billingEnabled": true},
		"/apis/gcp.managed.openshift.io/v1/wifconfigtemplates/" + template.Name: &template,
		"/v1/projects/-/serviceAccounts/" + rendered.WorkerServiceAccount:       &iamv1.ServiceAccount{Email: rendered.WorkerServiceAccount},
		networkPath: &compute.Network{SelfLink: selfLink},
		"/projects/test-project/regions/us-central1/subnetworks/customer-subnet": &compute.Subnetwork{Network: selfLink, PrivateIpGoogleAccess: true},
	}
	var roles []*iamv1.Role
	permissions := map[string]*iamv1.Permission{}
	for _, role := range rendered.CustomRoles {
		roles = append(roles, &iamv1.Role{Name: "projects/test-project/roles/" + role.ID, IncludedPermissions: role.Permissions})
		for _, name := range role.Permissions {
			permissions[name] = &iamv1.Permission{Name: name, CustomRolesSupportLevel: "SUPPORTED"}
		}
	}
	responses["/v1/projects/test-project/roles"] = map[string]any{"roles": roles}
	var permissionList []*iamv1.Permission
	for _, permission := range permissions {
		permissionList = append(permissionList, permission)
	}
	responses["/v1/permissions:queryTestablePermissions"] = map[string]any{"permissions": permissionList}
	var enabledServices []map[string]string
	for _, name := range services.RequiredServices {
		enabledServices = append(enabledServices, map[string]string{"name": "projects/123456789/services/" + name, "state": "ENABLED"})
	}
	responses["/v1/projects/test-project/services:batchGet"] = map[string]any{"services": enabledServices}
	projectPolicy := &cloudresourcemanager.Policy{}
	for _, grant := range rendered.ProjectRoleBindings {
		projectPolicy.Bindings = append(projectPolicy.Bindings, &cloudresourcemanager.Binding{Role: grant.Role, Members: []string{grant.Member}})
	}
	responses["/v1/projects/test-project:getIamPolicy"] = projectPolicy
	policies := map[string]*iamv1.Policy{}
	addGrant := func(email, member, role string) {
		path := "/v1/projects/test-project/serviceAccounts/" + email + ":getIamPolicy"
		if policies[path] == nil {
			policies[path] = &iamv1.Policy{}
		}
		policies[path].Bindings = append(policies[path].Bindings, &iamv1.Binding{Role: role, Members: []string{member}})
	}
	for _, account := range rendered.ServiceAccounts {
		receipt.ServiceAccounts[account.Component] = account.Email
		responses["/v1/projects/-/serviceAccounts/"+account.Email] = &iamv1.ServiceAccount{Email: account.Email}
	}
	for _, grant := range rendered.WorkloadIdentityBindings {
		addGrant(grant.ServiceAccountEmail, grant.Member, grant.Role)
	}
	for _, grant := range rendered.WorkerServiceAccountGrants {
		addGrant(grant.OnServiceAccount, grant.Member, grant.Role)
	}
	for path, policy := range policies {
		responses[path] = policy
	}
	poolPath := "/v1/projects/test-project/locations/global/workloadIdentityPools/" + rendered.WorkloadIdentityPool
	responses[poolPath] = &iamv1.WorkloadIdentityPool{State: "ACTIVE"}
	responses[poolPath+"/providers/"+rendered.WorkloadIdentityProvider.ID] = &iamv1.WorkloadIdentityPoolProvider{State: "ACTIVE", Oidc: &iamv1.Oidc{IssuerUri: rendered.OIDCIssuerURL}}
	var allCallerPermissions []string
	for _, cat := range [][]string{
		{"iam.roles.create", "iam.roles.delete", "iam.roles.get", "iam.roles.list", "iam.roles.undelete", "iam.roles.update"},
		{"iam.serviceAccounts.create", "iam.serviceAccounts.delete", "iam.serviceAccounts.get", "iam.serviceAccounts.getIamPolicy", "iam.serviceAccounts.list", "iam.serviceAccounts.setIamPolicy"},
		{"iam.workloadIdentityPoolProviders.create", "iam.workloadIdentityPoolProviders.delete", "iam.workloadIdentityPoolProviders.get", "iam.workloadIdentityPoolProviders.list", "iam.workloadIdentityPools.create", "iam.workloadIdentityPools.delete", "iam.workloadIdentityPools.get", "iam.workloadIdentityPools.list"},
		{"resourcemanager.projects.get", "resourcemanager.projects.getIamPolicy", "resourcemanager.projects.setIamPolicy"},
	} {
		allCallerPermissions = append(allCallerPermissions, cat...)
	}
	responses["/v1/projects/test-project:testIamPermissions"] = map[string]any{"permissions": allCallerPermissions}
	networkRead := &atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if servePreflightQuotaResponse(w, r) {
			return
		}
		_, readPolicy := policies[r.URL.Path]
		readOnlyPost := r.Method == http.MethodPost && (readPolicy || r.URL.Path == "/v1/projects/test-project:getIamPolicy" || r.URL.Path == "/v1/permissions:queryTestablePermissions" || r.URL.Path == "/v1/projects/test-project:testIamPermissions")
		if r.Method != http.MethodGet && !readOnlyPost {
			t.Errorf("unexpected write: %s %s", r.Method, r.URL.Path)
			http.Error(w, "write refused", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if failIAM && r.URL.Path == "/v1/projects/test-project/roles" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"denied"}}`))
			return
		}
		if r.URL.Path == networkPath {
			networkRead.Store(true)
		}
		response, found := responses[r.URL.Path]
		if !found {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Errorf("encoding response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	opts := []option.ClientOption{option.WithEndpoint(server.URL), option.WithHTTPClient(server.Client())}
	serviceClient, err := services.NewClient(t.Context(), "test-project", opts...)
	if err != nil {
		t.Fatal(err)
	}
	iamClient, err := gcpiam.NewClient(t.Context(), "test-project", opts...)
	if err != nil {
		t.Fatal(err)
	}
	networkClient, err := networking.NewClient(t.Context(), "test-project", "us-central1", opts...)
	if err != nil {
		t.Fatal(err)
	}
	dnsClient, err := dns.NewClient(t.Context(), "test-project", opts...)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := platformapi.NewClientForTest(server.URL, "test-project")
	if err != nil {
		t.Fatal(err)
	}
	return preflightClients{
		readiness: func(ctx context.Context) (*services.ReadinessReport, error) {
			return serviceClient.CheckReadinessReport(ctx, opts...)
		},
		platform: platform, iam: iamClient, network: networkClient, dns: dnsClient,
	}, receipt, &network.CreateOutput{ProjectID: "test-project", Region: "us-central1", NetworkName: "customer-vpc", SubnetName: "customer-subnet"}, networkRead
}

func TestPreflightThroughRoot(t *testing.T) {
	for _, tc := range []struct {
		name, format, wantErr                              string
		failIAM, enableIngress, badIngress, missingIngress bool
	}{
		{name: "text ready", format: "text", enableIngress: true},
		{name: "JSON ready", format: "json", enableIngress: true},
		{name: "YAML ready", format: "yaml", enableIngress: true},
		{name: "text IAM failure still checks network", format: "text", failIAM: true},
		{name: "JSON IAM failure still checks network", format: "json", failIAM: true},
		{name: "YAML IAM failure still checks network", format: "yaml", failIAM: true},
		{name: "ingress mismatch is blocked", format: "json", enableIngress: true, badIngress: true},
		{name: "disabled ingress does not use receipt email", format: "json", badIngress: true},
		{name: "missing ingress is blocked", format: "json", enableIngress: true, missingIngress: true, wantErr: "missing required service account: ingress-op"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"OSD_PROJECT", "OSD_REGION", "OSD_ENVIRONMENT", "OSD_API_ENDPOINT", "OSD_OIDC_ENDPOINT", "OSD_VERBOSITY", "GCPHCPCTL_PROJECT", "GCPHCPCTL_REGION", "GCPHCPCTL_ENVIRONMENT", "GCPHCPCTL_API_ENDPOINT", "GCPHCPCTL_OIDC_ENDPOINT", "GCPHCPCTL_VERBOSITY"} {
				t.Setenv(name, "")
			}
			dir := t.TempDir()
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(dir, "no-credentials.json"))
			clients, receipt, networkConfig, networkRead := preflightFixture(t, tc.failIAM)
			if tc.badIngress {
				receipt.ServiceAccounts["ingress-op"] = "wrong-ingress@test-project.iam.gserviceaccount.com"
			}
			if tc.missingIngress {
				delete(receipt.ServiceAccounts, "ingress-op")
			}
			iamData, err := json.Marshal(receipt)
			if err != nil {
				t.Fatal(err)
			}
			networkData, err := json.Marshal(networkConfig)
			if err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{
				"config.yaml": []byte("project: file-project\nregion: us-central1\noutput: " + tc.format + "\napi_endpoint: https://api.example.test\noidc_endpoint: https://oidc.example.test\n"),
				"iam.json":    iamData, "network.json": networkData,
			}
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			root := newRootCmd()
			root.SetContext(context.WithValue(t.Context(), preflightClientsKey{}, clients))
			var out, stderr bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&stderr)
			root.SetArgs([]string{"preflight", "--config", filepath.Join(dir, "config.yaml"), "--project", "test-project", "--iam-config-file", filepath.Join(dir, "iam.json"), "--network-config-file", filepath.Join(dir, "network.json"), fmt.Sprintf("--enable-ingress=%t", tc.enableIngress)})
			err = root.Execute()
			for name, want := range files {
				data, readErr := os.ReadFile(filepath.Join(dir, name))
				if readErr != nil || !bytes.Equal(data, want) {
					t.Fatalf("input %s changed: %v", name, readErr)
				}
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			blocked := tc.failIAM || (tc.enableIngress && tc.badIngress)
			if (err != nil) != blocked {
				t.Fatalf("error = %v, blocked = %v\nstdout: %s\nstderr: %s", err, blocked, out.String(), stderr.String())
			}
			if !networkRead.Load() {
				t.Fatal("network check did not run")
			}
			if tc.format == "text" {
				status := "PASS"
				if blocked {
					status = "FAIL (1 failure(s))"
				}
				if !strings.Contains(out.String(), "Preflight: "+status) || (!strings.Contains(out.String(), "Existing network") || !strings.Contains(out.String(), "VPC and subnet verified")) {
					t.Fatalf("missing check results: %s", out.String())
				}
				return
			}
			body := out.Bytes()
			if tc.format == "yaml" {
				body, err = yaml.YAMLToJSON(body)
				if err != nil {
					t.Fatal(err)
				}
			}
			var report preflightReport
			if err := json.Unmarshal(body, &report); err != nil {
				t.Fatalf("invalid structured output: %s\n%v", body, err)
			}
			checks := map[string]bool{}
			for _, check := range report.Checks {
				checks[check.Name] = check.Passed
			}
			if report.Ready == blocked || report.Project != "test-project" || !checks["Project readiness"] || !checks["Existing network"] || checks["Existing IAM"] == blocked {
				t.Fatalf("unexpected report: %+v", report)
			}
			if !blocked && (report.Permissions == nil || len(report.Permissions.Permissions) == 0) {
				t.Fatal("permission check did not run")
			}
			if tc.enableIngress {
				found := false
				for _, finding := range report.IAM.Wiring {
					if finding.ID == "workloadIdentity.ingressEmail" {
						found = true
						if (finding.Status != iam.StatusMatches) != tc.badIngress {
							t.Fatalf("unexpected ingress finding: %+v", finding)
						}
					}
				}
				if !found {
					t.Fatal("ingress wiring was not checked")
				}
			}
		})
	}
}
