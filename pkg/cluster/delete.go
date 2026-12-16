package cluster

import (
	"fmt"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/clusterguard"
	"github.com/spf13/cobra"
)

func newDeleteCmd(effective *config.Config) *cobra.Command {
	var confirm bool

	cmd := &cobra.Command{
		Use:   "delete <cluster-name>",
		Short: "Delete a cluster",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf("cluster name is required\n\nUsage: %s", cmd.UseLine())
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if !confirm {
				return fmt.Errorf("--confirm is required to delete a cluster")
			}

			client := clientFromCmd(cmd)
			name := args[0]

			cluster, err := client.ResolveCluster(cmd.Context(), name)
			if err != nil {
				return err
			}

			if err := client.Clusters().Delete(cmd.Context(), cluster.Namespace, cluster.Name); err != nil {
				return fmt.Errorf("deleting cluster %s: %w", name, err)
			}

			// Pin the suggested get to this command's target: a fresh invocation
			// recomputes project and region from its own flags, env and config.
			target := clusterguard.NewTarget(cluster.Namespace, effective.Environment, effective.Region, effective.APIEndpoint != "")
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Cluster %s (project: %s) deletion initiated.\n"+
				"The deletion continues in the background. Do not run 'osd iam destroy' or 'osd network destroy' for this cluster until '%s' reports it is not found%s: its control plane needs that IAM and network to finish tearing down.\n",
				name, cluster.Namespace, target.Command("osd cluster get "+name), target.Note()); err != nil {
				return fmt.Errorf("cluster %s deletion was initiated, but writing the result failed: %w", name, err)
			}
			return nil
		},
	}

	cmd.Flags().BoolVar(&confirm, "confirm", false, "Confirm deletion (required)")
	return cmd
}
