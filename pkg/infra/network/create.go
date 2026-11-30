package network

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
)

const DefaultSubnetCIDR = "10.0.0.0/24"

// CreateOptions configures network creation. The worker firewall rule is not
// part of this command: the control-plane-operator owns and creates it for
// supported (OpenShift 5.0.0 GA+) payloads.
type CreateOptions struct {
	ProjectID  string
	Region     string
	InfraID    string
	VPCCidr    string
	OutputFile string
}

type CreateOutput struct {
	Region          string `json:"region"`
	ProjectID       string `json:"projectId"`
	InfraID         string `json:"infraId"`
	NetworkName     string `json:"networkName"`
	NetworkSelfLink string `json:"networkSelfLink"`
	SubnetName      string `json:"subnetName"`
	SubnetSelfLink  string `json:"subnetSelfLink"`
	SubnetCIDR      string `json:"subnetCidr"`
}

func NewCreateCommand() *cobra.Command {
	opts := &CreateOptions{
		VPCCidr: DefaultSubnetCIDR,
	}

	cmd := &cobra.Command{
		Use:   "create <infra-id>",
		Short: "Create GCP network infrastructure for a HyperShift cluster",
		Long: `Create network infrastructure including:
  - VPC network (custom subnet mode)
  - Subnet with Private Google Access

No Cloud Router or Cloud NAT is created: workers have no public internet
egress. Google APIs and image pulls are reached through Private Google Access.

The worker firewall rule (<infra-id>-internal-cluster) is owned and created by
the control-plane-operator; this command neither creates nor deletes it. Delete
any remaining rule before network destroy, because GCP refuses to delete the VPC
network while a firewall rule still references it.

All operations are idempotent and safe to run multiple times.`,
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
			return opts.Run(cmd.Context(), logger)
		},
	}

	cmd.Flags().StringVar(&opts.VPCCidr, "vpc-cidr", opts.VPCCidr, "CIDR block for the subnet")
	cmd.Flags().StringVar(&opts.OutputFile, "output-file", "", "Path to output JSON file with resource details (default: stdout)")

	return cmd
}

func (o *CreateOptions) ValidateInputs() error {
	if o.InfraID == "" {
		return fmt.Errorf("infra-id is required")
	}
	if o.ProjectID == "" {
		return fmt.Errorf("project is required")
	}
	if o.Region == "" {
		return fmt.Errorf("region is required")
	}
	if o.VPCCidr != "" {
		if _, _, err := net.ParseCIDR(o.VPCCidr); err != nil {
			return fmt.Errorf("vpc-cidr must be a valid CIDR: %w", err)
		}
	}
	return nil
}

// applyDefaults fills in values omitted by programmatic callers (for example
// cluster create --setup-infra).
func (o *CreateOptions) applyDefaults() {
	if o.VPCCidr == "" {
		o.VPCCidr = DefaultSubnetCIDR
	}
}

func (o *CreateOptions) Run(ctx context.Context, logger logr.Logger) error {
	result, err := o.CreateNetwork(ctx, logger)
	if err != nil {
		return err
	}

	if err := o.writeOutput(result, logger); err != nil {
		return err
	}
	logger.Info("Successfully created network infrastructure",
		"infraID", o.InfraID, "projectID", o.ProjectID, "region", o.Region)
	return nil
}

func (o *CreateOptions) CreateNetwork(ctx context.Context, logger logr.Logger) (*CreateOutput, error) {
	logger.Info("Creating GCP network infrastructure",
		"projectID", o.ProjectID, "region", o.Region, "infraID", o.InfraID)

	o.applyDefaults()

	mgr, err := NewManager(ctx, o.ProjectID, o.InfraID, o.Region, logger)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize network manager: %w", err)
	}

	result := &CreateOutput{
		Region:    o.Region,
		ProjectID: o.ProjectID,
		InfraID:   o.InfraID,
	}

	network, err := mgr.CreateNetwork(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create VPC network: %w", err)
	}
	result.NetworkName = network.Name
	result.NetworkSelfLink = network.SelfLink

	subnet, err := mgr.CreateSubnet(ctx, network.SelfLink, o.VPCCidr)
	if err != nil {
		return nil, fmt.Errorf("failed to create subnet: %w", err)
	}
	result.SubnetName = subnet.Name
	result.SubnetSelfLink = subnet.SelfLink
	result.SubnetCIDR = subnet.IpCidrRange

	return result, nil
}

func (o *CreateOptions) writeOutput(result *CreateOutput, logger logr.Logger) error {
	out := os.Stdout
	if len(o.OutputFile) > 0 {
		var err error
		out, err = os.Create(o.OutputFile)
		if err != nil {
			return fmt.Errorf("cannot create output file: %w", err)
		}
		defer func(out *os.File) {
			if err := out.Close(); err != nil {
				logger.Error(err, "Failed to close output file", "file", o.OutputFile)
			}
		}(out)
	}
	outputBytes, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to serialize result: %w", err)
	}
	_, err = out.Write(outputBytes)
	if err != nil {
		return fmt.Errorf("failed to write result: %w", err)
	}
	return nil
}
