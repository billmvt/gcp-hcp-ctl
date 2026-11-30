package network

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"
	"google.golang.org/api/compute/v1"
	"google.golang.org/api/googleapi"

	gcpnetworking "github.com/openshift-online/gcp-hcp-ctl/pkg/gcp/networking"
)

// Manager orchestrates network infrastructure lifecycle using the GCP Compute client.
type Manager struct {
	projectID string
	infraID   string
	region    string

	client *gcpnetworking.Client
	logger logr.Logger
}

func NewManager(ctx context.Context, projectID, infraID, region string, logger logr.Logger) (*Manager, error) {
	if projectID == "" {
		return nil, fmt.Errorf("projectID is required")
	}
	if infraID == "" {
		return nil, fmt.Errorf("infraID is required")
	}
	if region == "" {
		return nil, fmt.Errorf("region is required")
	}

	client, err := gcpnetworking.NewClient(ctx, projectID, region)
	if err != nil {
		return nil, fmt.Errorf("failed to create networking client: %w", err)
	}

	return &Manager{
		projectID: projectID,
		infraID:   infraID,
		region:    region,
		client:    client,
		logger:    logger,
	}, nil
}

// ============================================================================
// Create Methods
// ============================================================================

func (m *Manager) CreateNetwork(ctx context.Context) (*compute.Network, error) {
	networkName := m.formatNetworkName()
	m.logger.Info("Creating VPC network", "name", networkName)

	network := &compute.Network{
		Name:                  networkName,
		AutoCreateSubnetworks: false,
		Description:           fmt.Sprintf("HyperShift VPC for cluster %s", m.infraID),
		ForceSendFields:       []string{"AutoCreateSubnetworks"},
	}

	if err := m.client.InsertNetwork(ctx, network); err != nil {
		if isAlreadyExistsError(err) {
			m.logger.Info("VPC network already exists", "name", networkName)
			return m.client.GetNetwork(ctx, networkName)
		}
		return nil, fmt.Errorf("failed to create VPC network: %w", err)
	}

	m.logger.Info("Created VPC network", "name", networkName)
	return m.client.GetNetwork(ctx, networkName)
}

func (m *Manager) CreateSubnet(ctx context.Context, networkSelfLink, cidr string) (*compute.Subnetwork, error) {
	subnetName := m.formatSubnetName()
	m.logger.Info("Creating subnet", "name", subnetName, "cidr", cidr)

	subnet := &compute.Subnetwork{
		Name:                  subnetName,
		IpCidrRange:           cidr,
		Network:               networkSelfLink,
		Region:                m.region,
		PrivateIpGoogleAccess: true,
		Description:           fmt.Sprintf("HyperShift subnet for cluster %s", m.infraID),
	}

	if err := m.client.InsertSubnet(ctx, subnet); err != nil {
		if isAlreadyExistsError(err) {
			m.logger.Info("Subnet already exists", "name", subnetName)
			return m.client.GetSubnet(ctx, subnetName)
		}
		return nil, fmt.Errorf("failed to create subnet: %w", err)
	}

	m.logger.Info("Created subnet", "name", subnetName, "cidr", cidr)
	return m.client.GetSubnet(ctx, subnetName)
}

// ============================================================================
// Destroy Methods
// ============================================================================

func (m *Manager) DeleteSubnet(ctx context.Context) error {
	subnetName := m.formatSubnetName()
	m.logger.Info("Deleting subnet", "name", subnetName)

	if err := m.client.DeleteSubnet(ctx, subnetName); err != nil {
		if isNotFoundError(err) {
			m.logger.Info("Subnet not found, skipping", "name", subnetName)
			return nil
		}
		return fmt.Errorf("failed to delete subnet: %w", err)
	}

	m.logger.Info("Deleted subnet", "name", subnetName)
	return nil
}

func (m *Manager) DeleteNetwork(ctx context.Context) error {
	networkName := m.formatNetworkName()
	m.logger.Info("Deleting VPC network", "name", networkName)

	if err := m.client.DeleteNetwork(ctx, networkName); err != nil {
		if isNotFoundError(err) {
			m.logger.Info("VPC network not found, skipping", "name", networkName)
			return nil
		}
		return fmt.Errorf("failed to delete VPC network: %w", err)
	}

	m.logger.Info("Deleted VPC network", "name", networkName)
	return nil
}

// ============================================================================
// Formatting Helpers
// ============================================================================

func (m *Manager) formatNetworkName() string {
	return fmt.Sprintf("%s-network", m.infraID)
}

func (m *Manager) formatSubnetName() string {
	return fmt.Sprintf("%s-subnet", m.infraID)
}

// ============================================================================
// Error Helpers
// ============================================================================

func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == 404
	}
	return false
}

func isAlreadyExistsError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == 409
	}
	return false
}
