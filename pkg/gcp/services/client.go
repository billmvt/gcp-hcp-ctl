// Package services provides a client for verifying that required Google
// Cloud services are enabled in a project, via the Service Usage API.
package services

import (
	"context"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/apierror"
	"google.golang.org/api/option"
	"google.golang.org/api/serviceusage/v1"
)

// stateEnabled is the Service Usage state of an enabled service.
const stateEnabled = "ENABLED"

// RequiredServices are the Google Cloud services that must be enabled in the
// target project before any infrastructure is created. Every entry is a
// service whose disablement demonstrably breaks the platform:
//
//   - iamcredentials.googleapis.com: not called by this CLI; the hosted
//     control plane uses it at runtime to exchange workload identity tokens
//     for service-account credentials, and node pools cannot create GCE
//     instances when it is disabled.
//   - dns.googleapis.com: the control plane creates a private Cloud DNS zone
//     for the cluster domain; without it workers cannot resolve the ignition
//     endpoint and never join.
//   - compute.googleapis.com: required by network setup (VPC, subnets,
//     firewall) and by node pool instance creation.
//   - networkservices / networkmanagement: required by ingress and
//     connectivity components.
//   - serviceusage.googleapis.com: required to check service enablement.
//   - servicedirectory.googleapis.com: required by private endpoint setup
//     and IAM contract permission validation.
//
// IAM and Resource Manager availability is checked by the actual API calls.
// Their Service Usage flags do not consistently reflect availability; explicit
// SERVICE_DISABLED errors identify the API and consumer project to enable.
var RequiredServices = []string{
	"iamcredentials.googleapis.com",
	"compute.googleapis.com",
	"dns.googleapis.com",
	"networkservices.googleapis.com",
	"networkmanagement.googleapis.com",
	"serviceusage.googleapis.com",
	"servicedirectory.googleapis.com",
}

// CheckEnabled verifies that every service in RequiredServices is enabled
// in project, using Application Default Credentials. It is the single
// preflight entry point for the CLI's infrastructure commands; each command
// invokes it once, before any resources are created.
func CheckEnabled(ctx context.Context, projectID string, logger logr.Logger) error {
	client, err := NewClient(ctx, projectID)
	if err != nil {
		return fmt.Errorf("failed to create Service Usage client: %w", err)
	}
	if err := client.CheckRequiredEnabled(ctx); err != nil {
		return err
	}
	logger.Info("Required Google Cloud services are enabled", "projectID", projectID)
	return nil
}

// Client wraps the GCP Service Usage API.
type Client struct {
	projectID string
	service   *serviceusage.Service
}

// NewClient creates a Service Usage client using Application Default
// Credentials.
func NewClient(ctx context.Context, projectID string, opts ...option.ClientOption) (*Client, error) {
	if projectID == "" {
		return nil, fmt.Errorf("projectID is required")
	}
	opts = append(opts, option.WithScopes(serviceusage.CloudPlatformScope))
	service, err := serviceusage.NewService(ctx, opts...)
	if err != nil {
		return nil, wrapAuthError("creating Service Usage client", err)
	}
	return &Client{projectID: projectID, service: service}, nil
}

// CheckRequiredEnabled verifies that every service in RequiredServices is
// enabled in the project, with a single batched Service Usage request. It
// returns an error listing every service that is not enabled, together with
// the gcloud command that enables them.
func (c *Client) CheckRequiredEnabled(ctx context.Context) error {
	checks, err := c.checkRequiredServices(ctx)
	if err != nil {
		return err
	}
	var disabled []string
	for _, check := range checks {
		if !check.Passed {
			disabled = append(disabled, check.Name)
		}
	}
	if len(disabled) > 0 {
		return fmt.Errorf("required Google Cloud services are not enabled in project %s: %s\n\n    %s",
			c.projectID, strings.Join(disabled, ", "), enableCommand(c.projectID, disabled))
	}
	return nil
}

func (c *Client) checkRequiredServices(ctx context.Context) ([]ReadinessCheck, error) {
	return c.checkServices(ctx, RequiredServices)
}

func (c *Client) checkServices(ctx context.Context, services []string) ([]ReadinessCheck, error) {
	parent := "projects/" + c.projectID
	names := make([]string, 0, len(services))
	for _, name := range services {
		names = append(names, fmt.Sprintf("%s/services/%s", parent, name))
	}
	resp, err := c.service.Services.BatchGet(parent).Names(names...).Context(ctx).Do()
	if err != nil {
		return nil, wrapAuthError("checking service enablement", err)
	}
	// BatchGet returns full resource names that may use the project number
	// rather than the project ID, so key states by the service name suffix.
	stateByName := make(map[string]string, len(resp.Services))
	for _, svc := range resp.Services {
		stateByName[serviceName(svc.Name)] = svc.State
	}
	var checks []ReadinessCheck
	for _, name := range services {
		check := ReadinessCheck{Name: name, Passed: stateByName[name] == stateEnabled, Detail: name, State: stateByName[name]}
		switch check.State {
		case stateEnabled:
			check.Status = "OK"
		case "DISABLED":
			check.Status = "FAIL"
			check.Detail += " is not enabled"
			check.Fix = enableCommand(c.projectID, []string{name})
		default:
			check.Status = "SKIP"
			check.Detail += " state is not reported by Google"
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func enableCommand(projectID string, services []string) string {
	return fmt.Sprintf("gcloud services enable %s --project %s", strings.Join(services, " "), projectID)
}

// serviceName extracts the service name from a full Service Usage resource
// name ("projects/<project>/services/<name>").
func serviceName(resource string) string {
	if i := strings.LastIndex(resource, "/services/"); i >= 0 {
		return resource[i+len("/services/"):]
	}
	return resource
}

func wrapAuthError(action string, err error) error {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "could not find default credentials"):
		return fmt.Errorf("%s: no GCP credentials found\n\n"+
			"    gcloud auth application-default login\n"+
			"  Or set GOOGLE_APPLICATION_CREDENTIALS to a service account key file", action)
	default:
		return apierror.Wrap(action, err)
	}
}
