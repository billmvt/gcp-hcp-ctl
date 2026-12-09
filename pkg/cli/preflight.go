package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/internal/exit"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/auth"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/cluster"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/apierror"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/dns"
	gcpiam "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/networking"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/services"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam/plan"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/network"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/internal/access"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/output"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
)

type preflightOptions struct {
	iamConfigFile     string
	networkConfigFile string
	enableIngress     bool
	checkIAMCreate    bool
}

type preflightClientsKey struct{}

type preflightClients struct {
	readiness func(context.Context) (*services.ReadinessReport, error)
	identity  func(context.Context) (*gcpiam.CallerIdentity, error)
	platform  *platformapi.Client
	iam       *gcpiam.Client
	network   *networking.Client
	dns       *dns.Client
}

type preflightCheck struct {
	Name   string               `json:"name"`
	Passed bool                 `json:"passed"`
	Status string               `json:"status"`
	Detail string               `json:"detail,omitempty"`
	Error  *apierror.Diagnostic `json:"error,omitempty"`
}

type preflightReport struct {
	Project           string                     `json:"project"`
	Identity          *gcpiam.CallerIdentity     `json:"identity,omitempty"`
	IdentityWarning   string                     `json:"identityWarning,omitempty"`
	ObservedServices  []services.ReadinessCheck  `json:"observedServices,omitempty"`
	Readiness         *services.ReadinessReport  `json:"readiness,omitempty"`
	Quotas            *preflightQuotaReport      `json:"quotas,omitempty"`
	Checks            []preflightCheck           `json:"checks"`
	CallerPermissions *iam.CallerPermissionCheck `json:"callerPermissions,omitempty"`
	IAM               *iam.Verification          `json:"iam,omitempty"`
	Permissions       *iam.PermissionCheck       `json:"permissionSupport,omitempty"`
	Ready             bool                       `json:"ready"`
	Status            string                     `json:"status"`
}

func newPreflightCmd(effective *config.Config) *cobra.Command {
	opts := &preflightOptions{}
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Check a project and existing infrastructure before cluster creation",
		Long: `Check project status, billing and required Google Cloud APIs without
creating or modifying resources. Google Cloud read credentials are required.

To check existing IAM and network resources, also pass --iam-config-file and
--network-config-file in the same formats accepted by cluster create. These
files can describe infrastructure provisioned by your own tooling. IAM checks
use the pinned catalog contract and need Platform API read access; the cluster
does not need to exist. Neither configuration file is changed. Pass
--enable-ingress when the later cluster create will also enable ingress.

  osd preflight --project PROJECT_ID
  osd preflight --project PROJECT_ID --region us-central1 \
    --iam-config-file iam.json --network-config-file network.json
  osd preflight --project PROJECT_ID --check-iam-create  # also verify caller can run 'iam create'

This also reports Compute quota headroom and IAM/DNS usage. Pass --region to
include regional CPU, disk and address quotas. Low headroom produces warnings.
If a check cannot be verified due to missing permissions or disabled APIs, it
is reported as a warning, not a failure - this doesn't mean there is a problem,
but you should verify with your GCP administrator that the resource is correctly
configured. Only checks that positively prove a problem (disabled API, missing
permissions, drift from expected IAM) are reported as failures.
Caller IAM permissions (cloudresourcemanager.projects.testIamPermissions) are
only checked with --check-iam-create; they are not needed when IAM is
provisioned externally (e.g. Terraform) and cluster create consumes existing SAs.
It does not check physical worker capacity, routing,
NAT or firewall reachability, and does not reserve capacity.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			switch {
			case strings.TrimSpace(effective.Project) == "":
				err = fmt.Errorf("project is required (set --project, OSD_PROJECT, or project in config)")
			case (opts.iamConfigFile == "") != (opts.networkConfigFile == ""):
				err = fmt.Errorf("pass both --iam-config-file and --network-config-file to check existing infrastructure")
			case opts.enableIngress && opts.iamConfigFile == "":
				err = fmt.Errorf("--enable-ingress requires --iam-config-file and --network-config-file")
			case opts.iamConfigFile != "" && effective.Region == "":
				err = fmt.Errorf("region is required when checking infrastructure (set --region, OSD_REGION, or region in config)")
			}
			if err != nil {
				return &exit.Error{Code: 2, Err: err}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.run(cmd, effective)
		},
	}
	cmd.Flags().StringVar(&opts.iamConfigFile, "iam-config-file", "", "Existing IAM configuration in the cluster-create receipt format")
	cmd.Flags().StringVar(&opts.networkConfigFile, "network-config-file", "", "Existing network configuration in the cluster-create format")
	cmd.Flags().BoolVar(&opts.enableIngress, "enable-ingress", false, "Check ingress wiring for cluster creation with --enable-ingress")
	cmd.Flags().BoolVar(&opts.checkIAMCreate, "check-iam-create", false, "Check caller permissions for 'iam create' (requires resourcemanager.projects.testIamPermissions)")
	return cmd
}

func (o *preflightOptions) run(cmd *cobra.Command, effective *config.Config) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer cancel()
	clients, _ := ctx.Value(preflightClientsKey{}).(preflightClients)
	var proposed *gcpv1.Cluster
	platform := clients.platform
	if o.iamConfigFile != "" {
		info, err := discovery.NewResolver().Region(ctx, effective)
		if err != nil {
			return err
		}
		if info.OIDCIssuer == "" {
			return discovery.EndpointRequiredError(discovery.KindOIDC, effective.Environment)
		}
		if info.PlatformAPIEndpoint == "" {
			return discovery.EndpointRequiredError(discovery.KindAPI, effective.Environment)
		}
		proposed, err = cluster.LoadInfrastructureConfig(o.iamConfigFile, o.networkConfigFile, effective.Project, effective.Region, info.OIDCIssuer, o.enableIngress)
		if err != nil {
			return err
		}
		if proposed.Spec.Platform.GCP.Region != effective.Region {
			return fmt.Errorf("network config region %q does not match configured region %q", proposed.Spec.Platform.GCP.Region, effective.Region)
		}
		if platform == nil {
			platform, err = platformapi.NewClient(info.PlatformAPIEndpoint, effective.Project, auth.NewTokenSource(auth.PlatformAPIAudience))
			if err != nil {
				return err
			}
		}
	}
	checkReadiness := clients.readiness
	if checkReadiness == nil {
		serviceClient, err := services.NewClient(ctx, effective.Project)
		if err != nil {
			return err
		}
		checkReadiness = func(ctx context.Context) (*services.ReadinessReport, error) {
			return serviceClient.CheckReadinessReport(ctx)
		}
	}
	report := &preflightReport{Project: effective.Project, Ready: true}
	fmt.Fprintln(cmd.ErrOrStderr(), "Checking project status, billing and required APIs...")
	readiness, readinessErr := checkReadiness(ctx)
	report.Readiness = readiness
	if readiness != nil {
		hasFail := false
		hasWarn := false
		for _, check := range append([]services.ReadinessCheck{readiness.Project, readiness.Billing}, readiness.Services...) {
			if check.Status == "FAIL" {
				hasFail = true
			} else if check.Status == "WARN" || check.Status == "SKIP" {
				hasWarn = true
			}
		}
		if hasFail {
			if readinessErr == nil {
				readinessErr = readiness.Err()
			}
			report.add("Project readiness", readinessErr)
		} else if hasWarn {
			detail := "Some checks couldn't be verified - see warnings below. This doesn't mean there is a problem. Please verify with your GCP administrator that the project, billing, and required APIs are correctly configured."
			report.addWarn("Project readiness", detail, nil)
		} else {
			report.add("Project readiness", readinessErr)
		}
	} else {
		report.add("Project readiness", readinessErr)
	}
	// Caller IAM permissions are only for `iam create` — not for base preflight.
	// Base preflight (no --check-iam-create) must not require cloudresourcemanager
	// testIamPermissions, which is not needed when IAM is provisioned
	// externally (e.g. Terraform) and `cluster create` consumes existing SAs.
	callerCloud := clients.iam
	var iamClientErr error
	if callerCloud == nil {
		callerCloud, iamClientErr = gcpiam.NewClient(ctx, effective.Project)
		if o.checkIAMCreate && iamClientErr != nil {
			report.add("Caller IAM permissions", iamClientErr)
		}
	}
	clients.iam = callerCloud
	if o.checkIAMCreate && callerCloud != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "Checking caller IAM permissions for resource creation...")
		callerCheck := iam.CheckCallerPermissions(ctx, callerCloud)
		report.CallerPermissions = &callerCheck
		if len(callerCheck.Warnings) != 0 && len(callerCheck.Categories) == 0 {
			report.addWarn("Caller IAM permissions", callerCheck.Warnings[0], nil)
		} else if len(callerCheck.Blocking) != 0 {
			callerErr := fmt.Errorf("%s\n%s", strings.Join(callerCheck.Blocking, "; "), callerCheck.Remediation(effective.Project))
			report.add("Caller IAM permissions", callerErr)
		} else {
			report.add("Caller IAM permissions", nil)
		}
	}
	if proposed != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "Checking existing IAM resources and grants...")
		cloud := callerCloud
		err := iamClientErr
		if err == nil {
			report.IAM, err = (&iam.VerifyOptions{ProjectID: effective.Project, ClusterName: "proposed infrastructure"}).VerifyConfiguration(ctx, proposed, platform.WIFConfigTemplates(), cloud)
			if err == nil && !report.IAM.InSync {
				err = fmt.Errorf("%d IAM finding(s) require attention", report.IAM.DriftCount())
			}
		}
		if err != nil && apierror.From(err) != nil {
			report.addWarn("Existing IAM", "We couldn't verify existing IAM resources - "+err.Error()+"\n\nThis doesn't mean they are incorrect or missing. Please verify with your GCP administrator that the IAM resources match the expected configuration and that you have permission to view them.", err)
		} else {
			report.add("Existing IAM", err)
		}
		if report.IAM != nil && report.IAM.InSync {
			fmt.Fprintln(cmd.ErrOrStderr(), "Checking IAM permission support and required APIs...")
			roles := make([]plan.CustomRole, 0, len(report.IAM.Roles))
			for _, role := range report.IAM.Roles {
				roles = append(roles, plan.CustomRole{ID: role.ID, Permissions: role.ExpectedPermissions})
			}
			permissions := iam.CheckPermissions(ctx, cloud, roles)
			report.Permissions = &permissions
			var permissionErr error
			if len(permissions.Blocking) != 0 {
				permissionErr = fmt.Errorf("%s", strings.Join(permissions.Blocking, "; "))
			}
			report.add("IAM permission support", permissionErr)
		}
		fmt.Fprintln(cmd.ErrOrStderr(), "Checking existing VPC and subnet...")
		networkCloud := clients.network
		var networkErr error
		if networkCloud == nil {
			networkCloud, networkErr = networking.NewClient(ctx, effective.Project, effective.Region)
		}
		clients.network = networkCloud
		if networkErr == nil {
			gcp := proposed.Spec.Platform.GCP
			networkErr = network.Verify(ctx, networkCloud, gcp.Network, gcp.Subnet)
		}
		if networkErr != nil {
			diag := apierror.From(networkErr)
			if diag != nil && diag.Code == 404 {
				report.add("Existing network", networkErr)
			} else if diag != nil {
				report.addWarn("Existing network", "We couldn't verify the existing VPC and subnet - "+networkErr.Error()+"\n\nThis doesn't mean they are missing or incorrect. Please verify with your GCP administrator that the network exists and you have permission to view it.", networkErr)
			} else {
				report.add("Existing network", networkErr)
			}
		} else {
			report.add("Existing network", networkErr)
		}
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "Checking quota headroom and IAM/DNS usage...")
	report.checkQuotas(ctx, effective, clients, iamClientErr)
	if o.checkIAMCreate && callerCloud != nil {
		identify := clients.identity
		if identify == nil {
			identify = callerCloud.CallerIdentity
		}
		var identityErr error
		report.Identity, identityErr = identify(ctx)
		if identityErr != nil {
			report.IdentityWarning = identityErr.Error()
		}
	}
	return report.write(cmd)
}

func (r *preflightReport) add(name string, err error) {
	check := preflightCheck{Name: name, Passed: err == nil, Status: "OK"}
	if err != nil {
		check.Status = "FAIL"
		check.Detail = err.Error()
		check.Error = apierror.From(err)
		r.Ready = false
	}
	r.Checks = append(r.Checks, check)
}

func (r *preflightReport) addWarn(name, detail string, err error) {
	check := preflightCheck{Name: name, Passed: true, Status: "WARN", Detail: detail, Error: apierror.From(err)}
	if detail == "" && err != nil {
		check.Detail = err.Error()
	}
	r.Checks = append(r.Checks, check)
}

func (r *preflightReport) write(cmd *cobra.Command) error {
	r.Status = "READY"
	if !r.Ready {
		r.Status = "INCOMPLETE"
		for _, check := range r.Checks {
			if !check.Passed && (check.Status == "FAIL" || check.Status == "") {
				r.Status = "BLOCKED"
			}
		}
	}
	if access.Format(cmd) != output.FormatText {
		if err := access.Structured(cmd, r); err != nil {
			return err
		}
	} else if err := r.writeText(cmd); err != nil {
		return err
	}
	if !r.Ready {
		if r.Status == "INCOMPLETE" {
			return fmt.Errorf("preflight could not verify all required checks; nothing was changed")
		}
		return fmt.Errorf("preflight checks failed; nothing was changed")
	}
	return nil
}

func (r *preflightReport) writeText(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	var writeErr error
	failures := 0
	warnings, skipped, info := 0, 0, 0
	useColor := output.ColorEnabled(out)
	write := func(format string, args ...interface{}) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintf(out, format, args...)
		}
	}
	colorTag := func(tag string) string {
		if !useColor {
			return fmt.Sprintf("%-6s", tag)
		}
		padded := fmt.Sprintf("%-6s", tag)
		switch tag {
		case "OK", "PASS":
			return "\033[32m" + padded + "\033[0m"
		case "WARN":
			return "\033[33m" + padded + "\033[0m"
		case "SKIP", "INFO":
			return "\033[33m" + padded + "\033[0m"
		case "FAIL":
			return "\033[31m" + padded + "\033[0m"
		default:
			return padded
		}
	}
	statusLine := func(tag, detail string) {
		switch tag {
		case "FAIL":
			failures++
		case "WARN":
			warnings++
		case "SKIP":
			skipped++
		case "INFO":
			info++
		}
		tagStr := colorTag(tag)
		// Split detail into first line and rest for visual separation
		if detail == "" {
			write("  %s\n", tagStr)
			return
		}
		parts := strings.SplitN(detail, "\n", 2)
		firstLine := strings.TrimSpace(parts[0])
		write("  %s %s\n", tagStr, firstLine)
		if len(parts) > 1 {
			rest := strings.TrimSpace(parts[1])
			if rest != "" {
				for _, line := range strings.Split(rest, "\n") {
					line = strings.TrimSpace(line)
					if line == "" {
						write("\n")
						continue
					}
					if strings.HasPrefix(line, "gcloud ") {
						write("      %s\n", line)
					} else {
						write("         %s\n", line)
					}
				}
			}
		}
		// Add breathing room after WARN with multi-line exposition
		if tag == "WARN" && strings.Contains(detail, "doesn't mean") {
			write("\n")
		}
	}
	checkLine := func(passed bool, detail string) {
		tag := "OK"
		if !passed {
			tag = "FAIL"
		}
		statusLine(tag, detail)
	}
	section := func(title string) {
		if useColor {
			write("\n\033[1m%s\033[0m\n", title)
		} else {
			write("\n%s\n", title)
		}
	}
	write("%s\n", output.Header(out, fmt.Sprintf("Project %s", r.Project)))
	if r.Readiness != nil {
		for _, check := range []services.ReadinessCheck{r.Readiness.Project, r.Readiness.Billing} {
			statusLine(check.Status, check.Detail)
		}
		section("Required Google Cloud APIs")
		for _, check := range r.Readiness.Services {
			statusLine(check.Status, check.Detail)
		}
		if fix := r.Readiness.ServicesFix(); fix != "" {
			write("\n  Enable all missing APIs with:\n\n    %s\n", fix)
		}
		section("Optional Google Cloud APIs")
		for _, check := range r.Readiness.OptionalServices {
			statusLine(check.Status, check.Detail)
		}
	} else {
		for _, check := range r.Checks {
			if check.Name == "Project readiness" {
				checkLine(check.Passed, check.Detail)
			}
		}
	}
	if r.Quotas != nil {
		section(fmt.Sprintf("Compute quota headroom%s", func() string {
			if r.Quotas.Region != "" {
				return fmt.Sprintf(" (region: %s)", r.Quotas.Region)
			}
			return ""
		}()))
		for _, finding := range r.Quotas.Compute {
			statusLine(finding.Status, finding.Detail)
		}
		section("IAM and DNS usage")
		for _, finding := range r.Quotas.Objects {
			statusLine(finding.Status, finding.Detail)
		}
	}
	if r.CallerPermissions != nil {
		section("Caller IAM permissions")
		if r.Identity != nil {
			detail := r.Identity.Source
			if r.Identity.Type != "" {
				detail += " (" + r.Identity.Type + ")"
			}
			if r.Identity.Member != "" {
				statusLine("OK", "testing "+r.Identity.Member+" — "+detail)
			} else {
				statusLine("INFO", detail+"; account email unavailable")
			}
		}
		if r.IdentityWarning != "" {
			statusLine("WARN", r.IdentityWarning+"; permission results still use the configured credentials")
		}
		if len(r.CallerPermissions.Categories) > 0 {
			for _, category := range r.CallerPermissions.Categories {
				detail := fmt.Sprintf("%s (%s)", category.Name, category.Role)
				if !category.Passed {
					detail += ": missing " + strings.Join(category.Missing, ", ")
				}
				checkLine(category.Passed, detail)
			}
			remediation := r.CallerPermissions.Remediation(r.Project)
			if remediation != "" {
				// Ensure gcloud commands in remediation are on own lines
				for _, line := range strings.Split(remediation, "\n") {
					line = strings.TrimRight(line, " \n")
					if line == "" {
						write("\n")
						continue
					}
					if strings.Contains(strings.TrimSpace(line), "gcloud ") {
						write("  %s\n", strings.TrimSpace(line))
					} else {
						write("%s\n", line)
					}
				}
			}
		} else if len(r.CallerPermissions.Warnings) > 0 {
			for _, warning := range r.CallerPermissions.Warnings {
				statusLine("WARN", warning)
			}
		} else {
			for _, blocking := range r.CallerPermissions.Blocking {
				status := "SKIP"
				if r.CallerPermissions.Error != nil && r.CallerPermissions.Error.Code == 400 {
					status = "FAIL"
				}
				statusLine(status, blocking)
			}
		}
	} else {
		for _, check := range r.Checks {
			if check.Name == "Caller IAM permissions" {
				section("Caller IAM permissions")
				checkLine(check.Passed, check.Detail)
			}
		}
	}
	passedDetails := map[string]string{
		"Existing IAM":           "all IAM resources match the contract",
		"IAM permission support": "all custom-role permissions are supported",
		"Existing network":       "VPC and subnet verified",
	}
	for _, check := range r.Checks {
		if check.Name == "Project readiness" || check.Name == "Caller IAM permissions" {
			continue
		}
		section(check.Name)
		detail := check.Detail
		if check.Passed && detail == "" {
			detail = passedDetails[check.Name]
		}
		checkLine(check.Passed, detail)
	}
	if writeErr != nil {
		return writeErr
	}
	if r.IAM != nil {
		if err := iam.ReportVerification(cmd, r.IAM); err != nil {
			return err
		}
	}
	if r.Permissions != nil {
		for _, warning := range r.Permissions.Warnings {
			statusLine("WARN", warning)
		}
	}
	result := "PASS"
	resultColor := "\033[32m"
	if !r.Ready {
		resultColor = "\033[31m"
		result = fmt.Sprintf("FAIL (%d failure(s))", failures)
		if r.Status == "INCOMPLETE" {
			result = "FAIL (required checks could not be verified)"
		}
	}
	write("\n")
	if useColor {
		write("Summary: %d failure(s), %d warning(s), %d skipped, %d info\nPreflight: %s%s\033[0m\n", failures, warnings, skipped, info, resultColor, result)
	} else {
		write("Summary: %d failure(s), %d warning(s), %d skipped, %d info\nPreflight: %s\n", failures, warnings, skipped, info, result)
	}
	return writeErr
}