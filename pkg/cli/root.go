package cli

import (
	"fmt"
	"io"
	"os"

	"github.com/openshift-online/gcp-hcp-ctl/internal/exit"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/cli/auth"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/cluster"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/httpdebug"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/network"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/nodepool"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/ops"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformrole"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/regions"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/role"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/rolebinding"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/update"
	versions "github.com/openshift-online/gcp-hcp-ctl/pkg/version"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/wifconfigtemplate"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// newRootCmd builds a fresh root command so each invocation (and each test) is
// independent of global state.
func newRootCmd() *cobra.Command {
	// cfg is both the target the persistent flags bind to and, after
	// PersistentPreRunE resolves flags/env/file (plus optional discovery), the
	// effective configuration that every subcommand reads.
	cfg := &config.Config{}
	var configPath string

	root := &cobra.Command{
		Use:   "osd",
		Short: "CLI for managing GCP Hosted Control Plane clusters",
		Long: `osd is the unified CLI for managing GCP Hosted Control Plane (HCP) clusters.

It provides commands for cluster lifecycle, infrastructure management,
and operational debugging of hosted control plane clusters on GCP.

Configuration priority: CLI flags > environment variables > config file (~/.osd/config.yaml).`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := loadConfig(cmd, configPath, cfg); err != nil {
				return err
			}
			maybeWarnOutdated(cmd, cfg)
			return nil
		},
	}

	flags := root.PersistentFlags()
	flags.StringVar(&cfg.Project, "project", "", "GCP project ID (env: OSD_PROJECT)")
	flags.StringVar(&cfg.Region, "region", "", "GCP region (env: OSD_REGION)")
	flags.StringVar(&cfg.Environment, "environment", "", "Environment for endpoint discovery; hidden from help (env: OSD_ENVIRONMENT)")
	flags.StringVarP(&cfg.Output, "output", "o", "text", "Output format: text, json, yaml")
	flags.IntVarP(&cfg.Verbosity, "v", "v", 0, "HTTP tracing to stderr (0-5: no HTTP tracing; 6: metadata; 7: request headers; 8: bodies and response headers; 9: curl/timing; 10: untruncated supported bodies; env: OSD_VERBOSITY)")
	flags.StringVar(&configPath, "config", "", "Config file path (default: ~/.osd/config.yaml)")
	flags.StringVar(&cfg.APIEndpoint, "api-endpoint", "", "Explicit platform API endpoint; overrides discovery (env: OSD_API_ENDPOINT)")
	flags.StringVar(&cfg.OIDCEndpoint, "oidc-endpoint", "", "Explicit OIDC issuer base URL; overrides discovery (env: OSD_OIDC_ENDPOINT)")

	// Keep environment and endpoint overrides available for internal and CI use
	// without advertising them: pflag omits hidden flags from help, and Cobra
	// renders both local and inherited flag blocks from the same usage text.
	_ = flags.MarkHidden("environment")
	_ = flags.MarkHidden("api-endpoint")
	_ = flags.MarkHidden("oidc-endpoint")

	// Accept --env as an alias for --environment on the root and all subcommands.
	root.SetGlobalNormalizationFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		if name == "env" {
			name = "environment"
		}
		return pflag.NormalizedName(name)
	})

	root.AddCommand(
		auth.NewAuthCmd(),
		newConfigCmd(cfg, &configPath),
		newPreflightCmd(cfg),
		ops.NewOpsCmd(),
		iam.NewIAMCmd(cfg),
		network.NewNetworkCmd(cfg),
		role.NewRoleCmd(),
		platformrole.NewPlatformRoleCmd(),
		wifconfigtemplate.NewWIFConfigTemplateCmd(),
		rolebinding.NewRoleBindingCmd(),
		cluster.NewClusterCmd(cfg),
		nodepool.NewNodePoolCmd(cfg),
		regions.NewRegionsCmd(),
		versions.NewVersionCmd(),
		update.NewUpdateCmd(version),
		newVersionCmd(),
		newCompletionCmd(root),
	)

	// Flag parse errors (unknown flags, invalid values) are usage errors:
	// the command never ran, so they exit 2 — never colliding with commands
	// whose documented exit 1 means a result (drift found, aborted).
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return &exit.Error{Code: 2, Err: err}
	})
	return root
}

// loadConfig resolves the effective configuration into cfg by merging CLI flags,
// environment variables, and the config file (in that priority). Endpoint
// discovery is not done here: commands that consume a service endpoint resolve it
// themselves (via discovery.Resolver.Region) so unrelated commands make no
// network call.
func loadConfig(cmd *cobra.Command, configPath string, cfg *config.Config) error {
	config.WarnIfMissing(configPath, cmd.ErrOrStderr())
	file, err := config.Load(configPath)
	if err != nil {
		return err
	}
	environment, err := config.FromEnvironment(func(name string) string {
		// An explicit flag wins even if the lower-priority environment is invalid.
		// Suppress both the OSD_ and legacy GCPHCPCTL_ verbosity names so the
		// flag also overrides the old variable.
		if cmd.Flags().Changed("v") && (name == "OSD_VERBOSITY" || name == "GCPHCPCTL_VERBOSITY") {
			return ""
		}
		return os.Getenv(name)
	})
	if err != nil {
		return err
	}
	// Publish the merged values: cobra's inherited flags and every subcommand read
	// cfg after this returns.
	*cfg = config.Resolve(*cfg, environment, *file, cmd.Flags().Changed("output"), cmd.Flags().Changed("v"))
	if cfg.Verbosity < 0 {
		return fmt.Errorf("--v must be a nonnegative integer")
	}
	var traceOutput io.Writer
	if cfg.Verbosity >= 6 {
		traceOutput = cmd.ErrOrStderr()
	}
	// Initialize before any subcommand discovery or client setup. A nil writer
	// explicitly disables a trace inherited from another invocation's context.
	cmd.SetContext(httpdebug.WithTrace(cmd.Context(), traceOutput, cfg.Verbosity))
	return nil
}

// Execute runs a fresh root command, printing any error to stderr. The error is
// returned so main can set a non-zero exit code.
func Execute() error {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return err
	}
	return nil
}
