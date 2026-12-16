package network

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/go-logr/logr"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/clusterguard"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
)

type DestroyOptions struct {
	ProjectID        string
	Region           string
	InfraID          string
	SkipConfirm      bool
	SkipClusterCheck bool
}

// NewDestroyCommand returns the "network destroy" command. effective is the
// resolved configuration; destroy uses it to reach the platform API for the
// cluster check.
func NewDestroyCommand(effective *config.Config) *cobra.Command {
	return newDestroyCommand(effective, discovery.NewResolver())
}

func newDestroyCommand(effective *config.Config, resolver clusterguard.Resolver) *cobra.Command {
	opts := &DestroyOptions{}
	guard := &clusterguard.Guard{Effective: effective, Resolver: resolver, Resources: "network", Match: usesNetwork}

	cmd := &cobra.Command{
		Use:   "destroy <infra-id>",
		Short: "Destroy GCP network infrastructure for a HyperShift cluster",
		Long: `Destroy all network resources in reverse dependency order:
  1. Cloud NAT (removed from router)
  2. Cloud Router
  3. Subnet
  4. VPC network

The control plane needs this network to tear down its own resources, so delete
the cluster first. Cluster deletion continues in the background after 'cluster
delete' returns, so destroy first asks the platform API whether a cluster with
this infra ID or on its VPC network (<infra-id>-network) still exists, live or
deleting, and refuses while one does. The
check uses the configured environment and region, and only sees the clusters
in that region your platform API access can list: it is a best-effort safety
net, not proof that no cluster uses the infra ID. When the check cannot run,
destroy refuses; --skip-cluster-check skips it, for when the platform API is
unavailable and you have confirmed the cluster is gone.

Firewall rules are not deleted by this command. Delete the HostedCluster first
so the control-plane-operator removes its rule, and delete any remaining
<infra-id>-internal-cluster or legacy <infra-id>-allow-kubelet rule manually:
GCP refuses to delete a VPC network while a firewall rule still references it.

All delete operations tolerate not-found errors (idempotent).`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			opts.InfraID = args[0]
			var err error
			opts.ProjectID, err = cmd.Flags().GetString("project")
			if err != nil {
				return fmt.Errorf("failed to read --project flag: %w", err)
			}
			opts.Region, err = cmd.Flags().GetString("region")
			if err != nil {
				return fmt.Errorf("failed to read --region flag: %w", err)
			}
			return opts.ValidateInputs()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := logr.FromSlogHandler(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

			if err := guard.Ensure(cmd, opts.ProjectID, opts.InfraID, opts.SkipClusterCheck, cmd.ErrOrStderr()); err != nil {
				return err
			}

			if !opts.SkipConfirm {
				confirmed, err := confirmDestroy(opts.InfraID, opts.ProjectID, opts.Region)
				if err != nil {
					return fmt.Errorf("failed to read destroy confirmation: %w", err)
				}
				if !confirmed {
					logger.Info("Destroy cancelled by user")
					return nil
				}
			}

			if err := opts.Run(cmd.Context(), logger); err != nil {
				return err
			}
			logger.Info("Successfully destroyed GCP network infrastructure")
			return nil
		},
	}

	cmd.Flags().BoolVar(&opts.SkipConfirm, "yes", false, "Skip confirmation prompt")
	clusterguard.AddSkipFlag(cmd, &opts.SkipClusterCheck)

	return cmd
}

// usesNetwork matches a cluster that uses the network destroy targets. The
// network names derive from the infra ID passed to 'network create', which
// need not equal the cluster's IAM infra ID, so match the VPC network too.
func usesNetwork(c *gcpv1.Cluster, infraID string) bool {
	if clusterguard.MatchInfraID(c, infraID) {
		return true
	}
	gcp := c.Spec.Platform.GCP
	return gcp != nil && gcp.Network == NetworkName(infraID)
}

func (o *DestroyOptions) ValidateInputs() error {
	if o.InfraID == "" {
		return fmt.Errorf("infra-id is required")
	}
	if o.ProjectID == "" {
		return fmt.Errorf("project is required")
	}
	if o.Region == "" {
		return fmt.Errorf("region is required")
	}
	return nil
}

func (o *DestroyOptions) Run(ctx context.Context, logger logr.Logger) error {
	return o.DestroyNetwork(ctx, logger)
}

func (o *DestroyOptions) DestroyNetwork(ctx context.Context, logger logr.Logger) error {
	logger.Info("Destroying GCP network infrastructure",
		"projectID", o.ProjectID, "region", o.Region, "infraID", o.InfraID)

	mgr, err := NewManager(ctx, o.ProjectID, o.InfraID, o.Region, logger)
	if err != nil {
		return fmt.Errorf("failed to initialize network manager: %w", err)
	}

	if err := mgr.DeleteNAT(ctx); err != nil {
		return fmt.Errorf("failed to delete Cloud NAT: %w", err)
	}

	if err := mgr.DeleteRouter(ctx); err != nil {
		return fmt.Errorf("failed to delete Cloud Router: %w", err)
	}

	if err := mgr.DeleteSubnet(ctx); err != nil {
		return fmt.Errorf("failed to delete subnet: %w", err)
	}

	if err := mgr.DeleteNetwork(ctx); err != nil {
		return fmt.Errorf("failed to delete VPC network: %w\n\nThis can happen when a firewall rule still references the network. This CLI does not delete firewall rules; if a remaining %s-internal-cluster or legacy %s-allow-kubelet rule exists, remove it manually, e.g.\n  gcloud compute firewall-rules delete %s-internal-cluster --project %s",
			err, o.InfraID, o.InfraID, o.InfraID, o.ProjectID)
	}

	return nil
}

func confirmDestroy(infraID, projectID, region string) (bool, error) {
	fmt.Fprintf(os.Stderr, "This will destroy all network resources for infra-id %q in project %q region %q.\n", infraID, projectID, region)
	fmt.Fprintf(os.Stderr, "  - Cloud NAT\n")
	fmt.Fprintf(os.Stderr, "  - Cloud Router\n")
	fmt.Fprintf(os.Stderr, "  - Subnet\n")
	fmt.Fprintf(os.Stderr, "  - VPC network\n")
	fmt.Fprintf(os.Stderr, "\nFirewall rules are not deleted. Remove any remaining rule first, or GCP will\n")
	fmt.Fprintf(os.Stderr, "refuse to delete the VPC network.\n")
	fmt.Fprintf(os.Stderr, "\nAre you sure? [y/N]: ")

	reader := bufio.NewReader(os.Stdin)
	response, err := reader.ReadString('\n')
	if err != nil {
		return false, fmt.Errorf("reading confirmation input: %w", err)
	}

	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes", nil
}
