package iam

import (
	"fmt"

	"github.com/openshift-online/gcp-hcp-ctl/internal/exit"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/spf13/cobra"
)

// NewIAMCmd returns the parent "iam" command with create/destroy subcommands.
// effective is the resolved (merged) configuration; `iam create` uses it to
// discover the OIDC issuer from --env/--region, or to read an explicitly
// configured one.
func NewIAMCmd(effective *config.Config) *cobra.Command {
	var iamCmd *cobra.Command
	iamCmd = &cobra.Command{
		Use:   "iam",
		Short: "Manage GCP IAM infrastructure for HyperShift clusters",
		Long: `Create and destroy Workload Identity Federation (WIF) infrastructure
including WIF pools, OIDC providers, and Google Service Accounts
with IAM role bindings.`,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if parent := iamCmd.Parent(); parent != nil && parent.PersistentPreRunE != nil {
				if err := parent.PersistentPreRunE(cmd, args); err != nil {
					return err
				}
			}
			return validateRequiredFlags(cmd)
		},
	}

	iamCmd.AddCommand(NewCreateCommand(effective))
	iamCmd.AddCommand(NewVerifyCommand(effective))
	iamCmd.AddCommand(NewUpdateCommand(effective))
	iamCmd.AddCommand(NewDestroyCommand(effective))

	return iamCmd
}

func validateRequiredFlags(cmd *cobra.Command) error {
	project, _ := cmd.Flags().GetString("project")
	if project == "" {
		return usageError(fmt.Errorf("--project is required (or set OSD_PROJECT)"))
	}
	return nil
}

// usageError marks a pre-run validation failure: the command did not run and
// nothing happened in the project, so the documented exit-1 meanings of the
// iam subcommands (drift found, aborted at confirmation) must not apply —
// usage and validation failures exit 2.
func usageError(err error) error {
	if err == nil {
		return nil
	}
	return &exit.Error{Code: 2, Err: err}
}

// exactArgs wraps cobra.ExactArgs so argument-count failures exit 2.
func exactArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		return usageError(cobra.ExactArgs(n)(cmd, args))
	}
}

// maximumNArgs wraps cobra.MaximumNArgs so argument-count failures exit 2.
func maximumNArgs(n int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		return usageError(cobra.MaximumNArgs(n)(cmd, args))
	}
}
