package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/apierror"
	"google.golang.org/api/cloudbilling/v1"
	"google.golang.org/api/cloudresourcemanager/v1"
	"google.golang.org/api/option"
)

type ReadinessCheck struct {
	Name   string               `json:"name"`
	Passed bool                 `json:"passed"`
	Detail string               `json:"detail"`
	Fix    string               `json:"fix,omitempty"`
	Error  *apierror.Diagnostic `json:"error,omitempty"`
	State  string               `json:"state,omitempty"`
	Status string               `json:"status"`
	cause  error
}

type ReadinessReport struct {
	ProjectID              string           `json:"projectId"`
	ProjectNumber          int64            `json:"projectNumber,omitempty"`
	Project                ReadinessCheck   `json:"project"`
	Billing                ReadinessCheck   `json:"billing"`
	Services               []ReadinessCheck `json:"services"`
	OptionalServices       []ReadinessCheck `json:"optionalServices,omitempty"`
	ServiceLookupSucceeded bool             `json:"serviceLookupSucceeded"`
}

func readinessCheck(name, detail string, err error) ReadinessCheck {
	check := ReadinessCheck{Name: name, Detail: detail, Passed: err == nil, cause: err}
	check.Status = "OK"
	if err != nil {
		check.Status = "FAIL"
		check.Detail = err.Error()
		check.Error = apierror.From(err)
	}
	return check
}

func (r *ReadinessReport) Err() error {
	var failures []error
	for _, check := range append([]ReadinessCheck{r.Project, r.Billing}, r.Services...) {
		if check.Passed || check.Status == "WARN" || check.Status == "SKIP" || check.Status == "INFO" {
			continue
		}
		if check.cause != nil {
			failures = append(failures, check.cause)
		} else {
			detail := check.Detail
			if check.Fix != "" {
				detail += "\n\n    " + check.Fix
			}
			failures = append(failures, errors.New(detail))
		}
	}
	return errors.Join(failures...)
}

func (r *ReadinessReport) ServicesFix() string {
	var names []string
	for _, check := range r.Services {
		if !check.Passed && check.Fix != "" {
			names = append(names, check.Name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return enableCommand(r.ProjectID, names)
}

// CheckReadinessReport runs independent read-only checks without stopping at a failure.
func (c *Client) CheckReadinessReport(ctx context.Context, opts ...option.ClientOption) (*ReadinessReport, error) {
	opts = append(opts, option.WithScopes(cloudresourcemanager.CloudPlatformScope))
	crm, err := cloudresourcemanager.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating project reader: %w", err)
	}
	billing, err := cloudbilling.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating billing reader: %w", err)
	}
	report := &ReadinessReport{ProjectID: c.projectID}
	project, err := crm.Projects.Get(c.projectID).Context(ctx).Do()
	switch {
	case err != nil:
		report.Project = readinessCheck("Project status", "", apierror.Wrap("cannot verify project status", err))
		report.Project.Status = "WARN"
		report.Project.Passed = true
		// Strip Fix from Detail to put gcloud on its own line
		errDetail := report.Project.Detail
		if report.Project.Error != nil && report.Project.Error.Fix != "" {
			errDetail = report.Project.Error.Message
			if report.Project.Error.Reason == "SERVICE_DISABLED" {
				errDetail = report.Project.Error.Service + " is disabled for " + report.Project.Error.Consumer + " (HTTP " + fmt.Sprintf("%d", report.Project.Error.Code) + ")"
			} else if report.Project.Error.Message != "" {
				errDetail = report.Project.Error.Message + " (HTTP " + fmt.Sprintf("%d", report.Project.Error.Code) + ")"
			}
		}
		fixPart := ""
		if report.Project.Error != nil && report.Project.Error.Fix != "" {
			fixPart = "\n\nIf you have permission, you can enable it with:\n\n    " + report.Project.Error.Fix
		}
		report.Project.Detail = "We couldn't verify that project '" + c.projectID + "' is ACTIVE - " + errDetail + "." + fixPart + "\n\nThis doesn't mean the project is missing or inactive. Please verify with your GCP administrator that the project exists and is ACTIVE."

	case project.LifecycleState != "ACTIVE":
		report.Project = readinessCheck("Project status", "", fmt.Errorf("project is not ACTIVE (state %q)", project.LifecycleState))
	default:
		report.ProjectNumber = project.ProjectNumber
		report.Project = readinessCheck("Project status", fmt.Sprintf("project number %d, state ACTIVE", project.ProjectNumber), nil)
	}
	if project != nil {
		report.Project.State = project.LifecycleState
	}
	info, err := billing.Projects.GetBillingInfo("projects/" + c.projectID).Context(ctx).Do()
	switch {
	case err != nil:
		report.Billing = readinessCheck("Billing", "", apierror.Wrap("cannot verify project billing", err))
		report.Billing.Status = "WARN"
		report.Billing.Passed = true
		errDetail := report.Billing.Detail
		if report.Billing.Error != nil {
			if report.Billing.Error.Reason == "SERVICE_DISABLED" && report.Billing.Error.Service != "" {
				errDetail = report.Billing.Error.Service + " is disabled for " + report.Billing.Error.Consumer + " (HTTP " + fmt.Sprintf("%d", report.Billing.Error.Code) + ")"
			} else if report.Billing.Error.Message != "" {
				errDetail = report.Billing.Error.Message + " (HTTP " + fmt.Sprintf("%d", report.Billing.Error.Code) + ")"
			}
		}
		fixPart := ""
		if report.Billing.Error != nil && report.Billing.Error.Fix != "" {
			fixPart = "\n\nIf you have permission, you can enable it with:\n\n    " + report.Billing.Error.Fix
		}
		report.Billing.Detail = "We couldn't verify billing for project '" + c.projectID + "' - " + errDetail + "." + fixPart + "\n\nThis doesn't mean billing is disabled. Please verify with your billing administrator that billing is enabled for this project."

	case !info.BillingEnabled:
		report.Billing = readinessCheck("Billing", "", errors.New("billing is not enabled on the project; ask your billing administrator to enable billing"))
	default:
		report.Billing = readinessCheck("Billing", "billing is enabled", nil)
	}
	checks, err := c.checkServices(ctx, append(append([]string{}, RequiredServices...), "storage.googleapis.com"))
	report.ServiceLookupSucceeded = err == nil
	if err != nil {
		diag := apierror.From(err)
		errStr := err.Error()
		// err.Error() already contains Fix on its own line with preamble - use it directly
		// Just ensure we don't add duplicate period
		if errStr != "" && !strings.HasSuffix(errStr, ".") && diag != nil && diag.Fix == "" {
			errStr += "."
		}
		// ErrorInfo can identify Service Usage as disabled in the target
		// project, even though the failed lookup cannot verify other APIs.
		// A different or unknown consumer may be the caller's quota project.
		serviceUsageDisabled := diag != nil && diag.Reason == "SERVICE_DISABLED" &&
			diag.Service == "serviceusage.googleapis.com" &&
			(diag.Consumer == "projects/"+c.projectID ||
				(report.ProjectNumber > 0 && diag.Consumer == fmt.Sprintf("projects/%d", report.ProjectNumber)))
		for _, name := range RequiredServices {
			check := readinessCheck(name, "", err)
			if name == "serviceusage.googleapis.com" && serviceUsageDisabled {
				check.State = "DISABLED"
				check.Fix = enableCommand(c.projectID, []string{name})
				report.Services = append(report.Services, check)
				continue
			}
			check.Status = "WARN"
			check.Passed = true
			check.Detail = "We couldn't verify whether '" + name + "' is enabled - Service Usage API unavailable: " + errStr + "\n\nThis doesn't mean it's disabled. Please verify with your GCP administrator that the required APIs are enabled."
			check.Error = diag
			report.Services = append(report.Services, check)
		}
		report.OptionalServices = []ReadinessCheck{{Name: "storage.googleapis.com", Status: "WARN", Passed: true, Detail: "We couldn't verify whether 'storage.googleapis.com' is enabled (optional) - Service Usage API unavailable: " + errStr + "\n\nThis doesn't mean it's disabled. Please verify with your GCP administrator if you use the internal image registry.", Error: diag}}
	} else {
		report.Services = checks[:len(RequiredServices)]
		optional := checks[len(RequiredServices)]
		optional.Fix = ""
		switch optional.State {
		case stateEnabled:
			optional.Detail += " (optional)"
		case "DISABLED":
			optional.Status = "INFO"
			optional.Detail += " (optional; used by the internal image registry)"
		}
		report.OptionalServices = []ReadinessCheck{optional}
	}
	return report, nil
}

// CheckReadiness checks project status, billing and required APIs without writes.
func (c *Client) CheckReadiness(ctx context.Context, opts ...option.ClientOption) error {
	report, err := c.CheckReadinessReport(ctx, opts...)
	if err != nil {
		return err
	}
	return report.Err()
}
