package iam

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/auth"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	gcpiam "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/iam"
	gcpservices "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/services"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/internal/access"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/output"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/wifconfigtemplate"
	"github.com/spf13/cobra"
)

// oidcResolver resolves the OIDC issuer for the region selected by the
// effective configuration.
type oidcResolver interface {
	Region(context.Context, *config.Config) (discovery.RegionInfo, error)
}

type CreateOptions struct {
	ProjectID     string
	InfraID       string
	ClusterName   string
	OutputFile    string
	OIDCIssuerURL string
	Version       string
	ChannelGroup  string
	DryRun        bool
}

// CreateOutput is the receipt's durable project-and-installation identity.
// projectId and projectNumber are required and always present — on complete,
// partial and blocked receipts alike — because both are read from the live
// project before any finding is computed. They are consumed by more than the
// wiring they name: workloadIdentity.projectNumber and the WIF audience use
// the number, and cluster create resolves its platform API namespace from
// these fields, making the receipt the natural seed for a local
// project-ID-to-number mapping.
type CreateOutput struct {
	ProjectID            string                 `json:"projectId"`
	ProjectNumber        string                 `json:"projectNumber"`
	InfraID              string                 `json:"infraId"`
	WorkloadIdentityPool WorkloadIdentityConfig `json:"workloadIdentityPool"`
	ServiceAccounts      map[string]string      `json:"serviceAccounts"`
}

type WorkloadIdentityConfig struct {
	PoolID     string `json:"poolId"`
	ProviderID string `json:"providerId"`
	Audience   string `json:"audience"`
}

// NewCreateCommand returns the "iam create" command. The issuer is taken from
// an explicit OIDC endpoint or discovered from --env/--region unless
// --oidc-issuer-url supplies the complete URL.
func NewCreateCommand(effective *config.Config) *cobra.Command {
	return newCreateCommand(effective, discovery.NewResolver())
}

func newCreateCommand(effective *config.Config, resolver oidcResolver) *cobra.Command {
	opts := &CreateOptions{}

	cmd := &cobra.Command{
		Use:   "create <infra-id>",
		Short: "Create GCP IAM infrastructure for a HyperShift cluster",
		Long: `Create Workload Identity Federation (WIF) infrastructure from the
IAM contract of a release:

  - Workload Identity Pool and OIDC Provider
  - Component Google Service Accounts with custom roles and WIF bindings

Use --version 5.0 to select the newest published release in that major.minor
and channel group. Production requires major.minor; other environments also
accept exact releases, including prereleases. The selected exact release is
fixed for the run and recorded in the receipt.

The --version release's catalog contract is resolved, planned and
preflighted against the project; blocking findings (collisions, tombstones,
ungrantable permissions, missing worker service account) stop the run before
anything is created. The run converges: existing resources with the planned
content are adopted, absent ones are created, and re-running after a partial
failure completes the remainder.

With --dry-run, resolve the contract and run the same read-only planning and
preflight checks, then print the plan without creating resources or writing a
receipt. Platform API and Google Cloud read access are still required. Blocking
findings are printed and cause a non-zero exit. Use -o json or -o yaml for a
structured preview.

The infra ID names the installation and everything derived from it (roles,
service accounts, WIF pool and provider, the OIDC issuer path). Pass it
explicitly, or pass --cluster-name to have a compliant ID generated from the
cluster name — the generated ID is printed and recorded in the receipt, and
must be re-used verbatim to re-run a partial create or to destroy later.

A receipt is written for non-dry-run creation once the contract is resolved and
the plan is rendered (default: stdout; --output-file to keep it). Failures
before that point — authentication, discovery, catalog resolution — exit
without a receipt: the run has not yet decided anything about the project.
Pass the receipt to 'osd cluster create --iam-config-file'. Only a
complete receipt may be wired into a cluster.`,
		Args:         maximumNArgs(1),
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.InfraID = args[0]
			}
			opts.ClusterName, _ = cmd.Flags().GetString("cluster-name")
			opts.ProjectID, _ = cmd.Flags().GetString("project")

			// Reject unsupported flag combinations before any discovery or
			// network work.
			if err := opts.validateCatalogFlow(); err != nil {
				return usageError(err)
			}
			if config.IsProductionEnvironment(effective.Environment) && !platformapi.IsMinorVersion(opts.Version) {
				return usageError(fmt.Errorf("--version must be major.minor (e.g. 5.0) in production; the exact release is selected from the channel catalog"))
			}

			// The generated-ID flow derives the infra ID inside the run,
			// against the resolved contract's length bound — its issuer URL
			// and input validation are deferred until the ID exists.
			if opts.InfraID == "" {
				return nil
			}

			// Derive the issuer URL only when the caller hasn't supplied a
			// complete issuer URL. An explicit OIDC endpoint is sufficient;
			// IAM never needs the platform API endpoint, so do not trigger
			// discovery (or fail on a discovery outage) for it.
			if err := opts.resolveOIDCIssuerURL(cmd.Context(), effective, resolver); err != nil {
				return usageError(err)
			}

			return usageError(opts.ValidateInputs())
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := logr.FromSlogHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
			return opts.runCreate(cmd, effective, resolver, logger)
		},
	}

	cmd.Flags().StringVar(&opts.ClusterName, "cluster-name", "", "Derive the infra ID from this cluster name (alternative to passing an infra ID)")
	cmd.Flags().StringVar(&opts.OutputFile, "output-file", "", "Path to write the JSON receipt to (default: stdout)")
	cmd.Flags().StringVar(&opts.OIDCIssuerURL, "oidc-issuer-url", "", "OIDC issuer URL for WIF provider (defaults to the discovered OIDC endpoint + /{infra-id})")
	cmd.Flags().StringVar(&opts.Version, "version", "", "Release whose IAM contract to create: major.minor in production; exact releases also supported in other environments (required)")
	cmd.Flags().StringVar(&opts.ChannelGroup, "channel-group", "stable", "Channel group the release must belong to")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Show the plan and preflight findings without creating resources or writing a receipt (requires read access)")
	// --version is deliberately not MarkFlagRequired: cobra's required-flag
	// error would exit 1, while validateCatalogFlow reports it as a usage
	// error (exit 2) with the catalog-driven guidance.

	return cmd
}

// resolveOIDCIssuerURL fills OIDCIssuerURL from an explicit OIDC endpoint or,
// when none is configured, from regional endpoint discovery. It is a no-op when
// the caller already supplied a complete issuer URL.
func (o *CreateOptions) resolveOIDCIssuerURL(ctx context.Context, effective *config.Config, resolver oidcResolver) error {
	if o.OIDCIssuerURL != "" {
		return nil
	}

	issuerEndpoint := effective.OIDCEndpoint
	if issuerEndpoint == "" {
		info, err := resolver.Region(ctx, effective)
		if err != nil {
			return err
		}
		issuerEndpoint = info.OIDCIssuer
	}
	if issuerEndpoint == "" {
		return discovery.EndpointRequiredError(discovery.KindOIDC, effective.Environment)
	}

	o.OIDCIssuerURL = fmt.Sprintf("%s/%s", strings.TrimRight(issuerEndpoint, "/"), o.InfraID)
	return nil
}

// validateCatalogFlow rejects unsupported flag combinations before any
// discovery or network work. The CLI is catalog-driven only; the legacy
// embedded-bindings engine was removed.
func (o *CreateOptions) validateCatalogFlow() error {
	if o.Version == "" {
		return fmt.Errorf("--version is required: iam create is catalog-driven; pass the release version whose IAM contract to create")
	}
	if o.ChannelGroup == "" {
		return fmt.Errorf("--channel-group is required")
	}
	if o.InfraID != "" && o.ClusterName != "" {
		return fmt.Errorf("pass either an infra ID or --cluster-name, not both")
	}
	if o.InfraID == "" && o.ClusterName == "" {
		return fmt.Errorf("an infra ID is required: pass one explicitly or pass --cluster-name to derive it from the cluster name")
	}
	return nil
}

func (o *CreateOptions) ValidateInputs() error {
	if o.InfraID == "" {
		return fmt.Errorf("infra-id is required")
	}
	if o.ProjectID == "" {
		return fmt.Errorf("project is required")
	}
	if o.OIDCIssuerURL == "" {
		return fmt.Errorf("--oidc-issuer-url is required when no OIDC endpoint is configured or discoverable via --env/--region")
	}
	return nil
}

// runCreate executes the catalog-driven create: resolve the contract, read
// current cloud state, preflight, then converge the plan onto the project.
// Unless --dry-run is set, a receipt is emitted on every exit path after
// planning: blocked when preflight refused (nothing was created), partial when
// the run stopped mid-way, complete on success. Interrupts (SIGINT/SIGTERM)
// flush a partial receipt before exiting.
func (o *CreateOptions) runCreate(cmd *cobra.Command, effective *config.Config, resolver oidcResolver, logger logr.Logger) error {
	ctx := cmd.Context()
	// The create needs the platform API for catalog resolution. An explicit
	// endpoint wins; otherwise regional discovery provides it. This is
	// separate from the issuer resolution in PreRunE, which never triggers
	// platform API discovery.
	endpoint, _ := cmd.Flags().GetString("api-endpoint")
	if strings.TrimSpace(endpoint) == "" {
		info, err := resolver.Region(ctx, effective)
		if err != nil {
			return err
		}
		endpoint = info.PlatformAPIEndpoint
	}
	if strings.TrimSpace(endpoint) == "" {
		return discovery.EndpointRequiredError(discovery.KindAPI, effective.Environment)
	}
	platform := access.Client(cmd)
	if platform == nil {
		client, err := platformapi.NewClient(endpoint, o.ProjectID, auth.NewTokenSource(auth.PlatformAPIAudience))
		if err != nil {
			return err
		}
		platform = client
	}

	// Freeze the release before generated-ID sizing or cloud work. Subsequent
	// contract reads use this exact version even if the catalog gains a patch.
	requested := o.Version
	version, err := platformapi.ResolveVersion(ctx, platform.Versions(), requested, o.ChannelGroup)
	if err != nil {
		return err
	}
	o.Version = version
	if version != requested {
		logger.Info("Resolved installation release", "requestedVersion", requested, "version", version, "channelGroup", o.ChannelGroup)
	}

	// The generated-ID flow: derive the infra ID from the cluster name,
	// against the resolved contract's length bound — the bound is the
	// contract's, not a CLI constant, so a tighter future contract is
	// respected. The ID is printed and recorded in the receipt; re-running
	// a partial create or destroying later requires re-using it verbatim.
	if o.InfraID == "" {
		resolved, err := wifconfigtemplate.Resolve(ctx, platform.Versions(), platform.WIFConfigTemplates(), o.Version, o.ChannelGroup)
		if err != nil {
			return err
		}
		o.InfraID, err = generateInfraID(o.ClusterName, int(resolved.Template.Spec.IAM.Naming.MaximumInfraIDLength))
		if err != nil {
			return err
		}
		if o.DryRun {
			fmt.Fprintf(cmd.ErrOrStderr(), "Generated infra ID for dry run: %s\n", o.InfraID)
		} else {
			fmt.Fprintf(cmd.ErrOrStderr(), "Generated infra ID: %s (re-use this exact ID to re-run a partial create and to destroy; it is recorded in the receipt)\n", o.InfraID)
		}
		if err := o.resolveOIDCIssuerURL(ctx, effective, resolver); err != nil {
			return err
		}
		if err := o.ValidateInputs(); err != nil {
			return err
		}
	}

	cloud, err := gcpiam.NewClient(ctx, o.ProjectID)
	if err != nil {
		return err
	}
	logger.Info("Checking caller IAM permissions")
	callerCheck := CheckCallerPermissions(ctx, cloud)
	if len(callerCheck.Blocking) != 0 {
		return fmt.Errorf("caller lacks required IAM permissions:\n  %s\n%s", strings.Join(callerCheck.Blocking, "\n  "), callerCheck.Remediation(o.ProjectID))
	}
	servicesClient, err := gcpservices.NewClient(ctx, o.ProjectID)
	if err != nil {
		return err
	}
	return o.runWithClients(cmd, cloud, servicesClient, platform.Versions(), platform.WIFConfigTemplates(), logger)
}

func (o *CreateOptions) runWithClients(cmd *cobra.Command, cloud applyClient, services serviceChecker, versions platformapi.VersionInterface, templates wifconfigtemplate.TemplateReader, logger logr.Logger) error {
	ctx := cmd.Context()
	logger.Info("Planning installation IAM", "version", o.Version, "channelGroup", o.ChannelGroup, "infraID", o.InfraID, "projectID", o.ProjectID)
	preview, err := (&PreviewOptions{
		ProjectID:     o.ProjectID,
		InfraID:       o.InfraID,
		Version:       o.Version,
		ChannelGroup:  o.ChannelGroup,
		OIDCIssuerURL: o.OIDCIssuerURL,
	}).Run(ctx, cloud, services, versions, templates)
	if err != nil {
		return err
	}
	if o.DryRun {
		if access.Format(cmd) == output.FormatText {
			err = renderPreview(cmd.OutOrStdout(), preview)
		} else {
			err = access.Structured(cmd, preview)
		}
		if err != nil {
			return err
		}
		if !preview.Ready {
			return fmt.Errorf("preflight found %d blocking condition(s); nothing was created", len(preview.Blocking))
		}
		return nil
	}
	receipt := newReceipt(preview)
	// A receipt-write failure is recorded inside the receipt under its
	// lock, so it is visible to the main flow even when the interrupt
	// handler performed the (failed) write: the exit paths below read it
	// with WriteError and fail the command rather than let a script read a
	// missing or stale receipt file.
	flush := func(status string) {
		_ = receipt.flush(status, func(rc *Receipt) error { return o.writeReceipt(cmd, rc) }, logger)
	}
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupted)
	go func() {
		if _, ok := <-interrupted; !ok {
			return
		}
		logger.Info("Interrupted; flushing partial receipt")
		receipt.mu.Lock()
		if receipt.Status == "" || receipt.pendingLocked() {
			receipt.Status = ReceiptPartial
		}
		receipt.mu.Unlock()
		flush("")
		os.Exit(130)
	}()

	// Preflight refused the plan: report and stop before any write.
	if !preview.Ready {
		if access.Format(cmd) == output.FormatText {
			if err := renderPreview(cmd.ErrOrStderr(), preview); err != nil {
				return err
			}
		}
		flush(ReceiptBlocked)
		return errors.Join(fmt.Errorf("preflight found %d blocking condition(s); nothing was created", len(preview.Blocking)), receipt.WriteError())
	}

	// Show the operator what is about to happen, then converge. Human-readable
	// progress goes to stderr; stdout stays clean for the receipt JSON.
	if access.Format(cmd) == output.FormatText {
		if err := renderPreview(cmd.ErrOrStderr(), preview); err != nil {
			return err
		}
	}
	logger.Info("Preflight clean, creating installation resources")
	if err := apply(ctx, preview, cloud, receipt, logger); err != nil {
		flush(ReceiptPartial)
		return errors.Join(err, receipt.WriteError())
	}
	created, preexisting := 0, 0
	for _, resource := range receipt.Resources {
		if resource.State == ReceiptCreated {
			created++
		} else {
			preexisting++
		}
	}
	logger.Info("Installation IAM converged", "created", created, "preexisting", preexisting, "fingerprint", preview.Fingerprint)
	flush(ReceiptComplete)
	if err := receipt.WriteError(); err != nil {
		return fmt.Errorf("the installation IAM converged, but the receipt could not be written — re-running create is safe, it converges and re-emits the receipt: %w", err)
	}
	return nil
}

// writeReceipt writes the receipt JSON to --output-file or stdout. In
// structured output modes (-o json/yaml) without --output-file the receipt
// goes through the structured writer. The caller must hold the receipt lock.
func (o *CreateOptions) writeReceipt(cmd *cobra.Command, receipt *Receipt) error {
	if o.OutputFile != "" {
		data, err := json.MarshalIndent(receipt, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to serialize receipt: %w", err)
		}
		if err := os.WriteFile(o.OutputFile, data, 0o600); err != nil {
			return fmt.Errorf("cannot write receipt file: %w", err)
		}
		return nil
	}
	if access.Format(cmd) != output.FormatText {
		return access.Structured(cmd, receipt)
	}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize receipt: %w", err)
	}
	_, err = cmd.OutOrStdout().Write(data)
	return err
}

// generateInfraID derives a contract-compliant infra ID from a cluster name:
// the sanitized, truncated name as a recognizable prefix plus a random hex
// suffix for uniqueness. The suffix makes the derivation a suggestion, not a
// stable mapping — the same cluster name yields a different ID on each call,
// so the caller must print and durably record the result (the receipt
// carries it).
//
// maxLength is the resolved contract's naming bound, so a tighter future
// contract is respected rather than producing an ID the planner would
// reject.
func generateInfraID(clusterName string, maxLength int) (string, error) {
	// The shortest possible generated ID is the "hc" fallback plus the
	// separator and suffix; a contract bound tighter than that cannot be
	// satisfied by generation and is the catalog's problem to fix.
	if maxLength < 7 {
		return "", fmt.Errorf("contract infra ID bound %d is too small to generate a compliant ID", maxLength)
	}
	sanitized := strings.ToLower(clusterName)
	sanitized = infraIDSanitizePattern.ReplaceAllString(sanitized, "")
	sanitized = strings.TrimLeft(sanitized, "-0123456789")
	sanitized = strings.Trim(sanitized, "-")

	b := make([]byte, 2)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating random suffix: %w", err)
	}
	suffix := hex.EncodeToString(b)

	prefix := sanitized
	// Reserve room for the separator and suffix; never a negative cap.
	maxPrefix := maxLength - len(suffix) - 1
	if maxPrefix < 1 {
		maxPrefix = 1
	}
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	if prefix == "" {
		prefix = "hc"
	}

	return prefix + "-" + suffix, nil
}

// infraIDSanitizePattern strips everything outside the infra ID alphabet.
var infraIDSanitizePattern = regexp.MustCompile(`[^a-z0-9-]`)
