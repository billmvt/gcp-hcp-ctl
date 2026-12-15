package network

import (
	"fmt"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/spf13/cobra"
)

// NewNetworkCmd returns the parent "network" command with create/destroy
// subcommands. effective is the resolved configuration; destroy uses it to
// reach the platform API for the cluster check.
func NewNetworkCmd(effective *config.Config) *cobra.Command {
	var networkCmd *cobra.Command
	networkCmd = &cobra.Command{
		Use:   "network",
		Short: "Manage GCP network infrastructure for HyperShift clusters",
		Long: `Create and destroy GCP network infrastructure including
VPC networks, subnets, Cloud Routers, and Cloud NAT.

The worker firewall rule (<infra-id>-internal-cluster) is owned and created by
the control-plane-operator. This CLI neither creates nor deletes it. Delete any
remaining rule before network destroy, because GCP refuses to delete a VPC
network while a firewall rule still references it.`,
		// Cobra does not chain PersistentPreRunE from parent commands;
		// manually invoke the parent's hook to ensure config loading runs.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if parent := networkCmd.Parent(); parent != nil && parent.PersistentPreRunE != nil {
				if err := parent.PersistentPreRunE(cmd, args); err != nil {
					return err
				}
			}
			return validateRequiredFlags(cmd)
		},
	}

	networkCmd.AddCommand(NewCreateCommand())
	networkCmd.AddCommand(NewDestroyCommand(effective))

	return networkCmd
}

func validateRequiredFlags(cmd *cobra.Command) error {
	project, err := cmd.Flags().GetString("project")
	if err != nil {
		return fmt.Errorf("failed to read --project flag: %w", err)
	}
	if project == "" {
		return fmt.Errorf("--project is required (or set OSD_PROJECT)")
	}
	region, err := cmd.Flags().GetString("region")
	if err != nil {
		return fmt.Errorf("failed to read --region flag: %w", err)
	}
	if region == "" {
		return fmt.Errorf("--region is required (or set OSD_REGION)")
	}
	return nil
}
