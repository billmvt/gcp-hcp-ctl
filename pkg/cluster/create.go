package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/iam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/infra/network"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const maxInfraIDLength = 12

// validInfraIDPattern matches the platform API's IAM validation of the
// installation identifier: no trailing hyphen, at most twelve characters.
var validInfraIDPattern = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,10}[a-z0-9])?$`)

func validateInfraID(id string) error {
	if len(id) > maxInfraIDLength {
		return fmt.Errorf("infra ID %q exceeds maximum length of %d characters", id, maxInfraIDLength)
	}
	if !validInfraIDPattern.MatchString(id) {
		return fmt.Errorf("infra ID %q is invalid: must start with a lowercase letter, contain only lowercase letters, digits, or hyphens, end with a letter or digit, and be at most %d characters (the platform API enforces the same shape)", id, maxInfraIDLength)
	}
	return nil
}

type createOptions struct {
	iamConfigFile     string
	networkConfigFile string
	enableIngress     bool
	endpointAccess    string
	version           string
	channelGroup      string
	dryRun            bool
	outputFmt         string
}

func newCreateCmd() *cobra.Command {
	opts := &createOptions{}

	cmd := &cobra.Command{
		Use:   "create <cluster-name>",
		Short: "Create a cluster",
		Long: `Create a cluster via the platform API server.

Requires pre-created IAM and network resources passed as config files:

  osd cluster create my-cluster \
    --iam-config-file receipt.json \
    --network-config-file network-output.json \
    --version 5.0

Use 'osd iam create' and 'osd network create' to provision
the required resources first. This gives you full control over network
topology, CIDR ranges, and connectivity to on-premises networks.

Use a major.minor version, such as 5.0. The platform selects and manages the
control-plane patch version. Exact releases remain available for development
and test environments.

The cluster Ingress capability is opt-in at creation time only: the IAM
receipt always carries the ingress-operator service account (the catalog
contract includes the ingress-op component), and passing --enable-ingress
asserts it is present and wires ingressEmail into the cluster. Without the
flag the field is omitted and Ingress stays disabled; it cannot be enabled
after the cluster exists.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf("cluster name is required\n\nUsage: %s", cmd.UseLine())
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return opts.run(cmd, args[0])
		},
	}

	cmd.Flags().StringVar(&opts.iamConfigFile, "iam-config-file", "", "Path to IAM config JSON from 'osd iam create' (required)")
	cmd.Flags().StringVar(&opts.networkConfigFile, "network-config-file", "", "Path to network config JSON from 'osd network create' (required)")
	cmd.Flags().BoolVar(&opts.enableIngress, "enable-ingress", false, "Enable the cluster Ingress capability (the IAM receipt already carries the ingress-op account); cannot be enabled after creation")
	cmd.Flags().StringVar(&opts.endpointAccess, "endpoint-access", "PublicAndPrivate", "API server endpoint access: Private or PublicAndPrivate")
	cmd.Flags().StringVar(&opts.version, "version", "", "OpenShift major.minor version (e.g. 5.0)")
	cmd.Flags().StringVar(&opts.channelGroup, "channel-group", "stable", "Release channel group")
	_ = cmd.Flags().MarkHidden("channel-group")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "Show payload without creating")
	cmd.Flags().StringVarP(&opts.outputFmt, "output", "o", "text", "Output format: text, json, yaml")

	return cmd
}

func (o *createOptions) run(cmd *cobra.Command, clusterName string) error {
	if o.iamConfigFile == "" {
		return fmt.Errorf("--iam-config-file is required; create IAM resources first with 'osd iam create'")
	}
	if o.networkConfigFile == "" {
		return fmt.Errorf("--network-config-file is required; create network resources first with 'osd network create'")
	}

	switch o.endpointAccess {
	case "Private", "PublicAndPrivate":
	default:
		return fmt.Errorf("--endpoint-access must be one of: Private, PublicAndPrivate")
	}

	if o.version == "" {
		return fmt.Errorf("--version is required (e.g. --version 5.0)")
	}
	environment, _ := cmd.Flags().GetString("environment")
	if config.IsProductionEnvironment(environment) && !platformapi.IsMinorVersion(o.version) {
		return fmt.Errorf("--version must be major.minor (e.g. 5.0); control-plane patch versions are managed by the platform")
	}
	if o.channelGroup == "" {
		return fmt.Errorf("--channel-group is required")
	}

	oidcBase := regionInfoFromCmd(cmd).OIDCIssuer
	if oidcBase == "" {
		environment, _ := cmd.Flags().GetString("environment")
		return discovery.EndpointRequiredError(discovery.KindOIDC, environment)
	}

	client := clientFromCmd(cmd)
	if err := validateVersion(cmd.Context(), client.Versions(), o.version, o.channelGroup); err != nil {
		return err
	}

	// The infra ID comes from the IAM receipt: 'iam create' ran first and
	// fixed it (it names everything the installation owns, including the
	// OIDC issuer path), so it is read and validated when the receipt is
	// parsed below.

	project, _ := cmd.Flags().GetString("project")
	region, _ := cmd.Flags().GetString("region")
	if region == "" {
		region = "us-central1"
	}

	bpo := buildPayloadOptions{
		clusterName:    clusterName,
		projectID:      project,
		region:         region,
		endpointAccess: o.endpointAccess,
		oidcEndpoint:   oidcBase,
		version:        o.version,
		channelGroup:   o.channelGroup,
		enableIngress:  o.enableIngress,
	}

	cluster, err := buildPayloadFromConfigs(o.iamConfigFile, o.networkConfigFile, bpo)
	if err != nil {
		return err
	}

	if o.dryRun {
		out := cmd.OutOrStdout()
		if _, err := fmt.Fprintln(out, "Dry run — would POST this payload:"); err != nil {
			return err
		}
		data, err := json.MarshalIndent(cluster, "", "  ")
		if err != nil {
			return fmt.Errorf("marshaling payload: %w", err)
		}
		_, err = fmt.Fprintln(out, string(data))
		return err
	}

	ns, err := client.Clusters().Namespace(bpo.projectID)
	if err != nil {
		return fmt.Errorf("resolving the platform namespace for project %s: %w", bpo.projectID, err)
	}
	created, err := client.Clusters().Create(cmd.Context(), ns, cluster)
	if err != nil {
		return decorateCreateError(err)
	}

	return printCluster(cmd.OutOrStdout(), created, o.outputFmt)
}

func validateVersion(ctx context.Context, versions platformapi.VersionInterface, version, channelGroup string) error {
	catalog, err := versions.List(ctx)
	if err != nil {
		return fmt.Errorf("validating version %q: %w", version, err)
	}

	_, err = platformapi.SelectVersion(catalog.Items, version, channelGroup)
	return err
}

func decorateCreateError(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("creating cluster: %w", err)
}

type buildPayloadOptions struct {
	clusterName    string
	infraID        string
	projectID      string
	region         string
	endpointAccess string
	oidcEndpoint   string
	version        string
	channelGroup   string
	enableIngress  bool
}

func (o buildPayloadOptions) issuerURL() string {
	return fmt.Sprintf("%s/%s", strings.TrimRight(o.oidcEndpoint, "/"), o.infraID)
}

// LoadInfrastructureConfig validates cluster-create files and returns their proposed wiring.
func LoadInfrastructureConfig(iamConfigFile, networkConfigFile, projectID, region, oidcEndpoint string, enableIngress bool) (*gcpv1.Cluster, error) {
	return buildPayloadFromConfigs(iamConfigFile, networkConfigFile, buildPayloadOptions{
		projectID: projectID, region: region, oidcEndpoint: oidcEndpoint, enableIngress: enableIngress,
	})
}

func buildPayloadFromConfigs(iamConfigFile, networkConfigFile string, opts buildPayloadOptions) (*gcpv1.Cluster, error) {
	iamData, err := os.ReadFile(iamConfigFile)
	if err != nil {
		return nil, fmt.Errorf("reading IAM config: %w", err)
	}
	var iamConfig iam.Receipt
	if err := json.Unmarshal(iamData, &iamConfig); err != nil {
		return nil, fmt.Errorf("parsing IAM config: %w", err)
	}
	if err := validateIAMReceipt(iamConfigFile, &iamConfig); err != nil {
		return nil, err
	}

	if iamConfig.InfraID == "" {
		return nil, fmt.Errorf("IAM config %s has no infra ID; regenerate it with 'osd iam create --version <version>'", iamConfigFile)
	}
	if err := validateInfraID(iamConfig.InfraID); err != nil {
		return nil, fmt.Errorf("IAM config: %w", err)
	}
	opts.infraID = iamConfig.InfraID
	if opts.projectID == "" {
		opts.projectID = iamConfig.ProjectID
	} else if iamConfig.ProjectID != "" && iamConfig.ProjectID != opts.projectID {
		// Refuse client-side with a clear message: the server would reject
		// the mismatched component account emails anyway, and --dry-run
		// would print a payload that could never be created.
		return nil, fmt.Errorf("IAM config projectId %q does not match --project %q; the receipt's resources live in its own project", iamConfig.ProjectID, opts.projectID)
	}

	networkData, err := os.ReadFile(networkConfigFile)
	if err != nil {
		return nil, fmt.Errorf("reading network config: %w", err)
	}
	var netConfig network.CreateOutput
	if err := json.Unmarshal(networkData, &netConfig); err != nil {
		return nil, fmt.Errorf("parsing network config: %w", err)
	}
	if netConfig.ProjectID != "" && netConfig.ProjectID != opts.projectID {
		return nil, fmt.Errorf("network config projectId %q does not match IAM config projectId %q", netConfig.ProjectID, opts.projectID)
	}
	if netConfig.Region != "" {
		opts.region = netConfig.Region
	}

	return assemblePayload(&iamConfig, &netConfig, opts)
}

// validateIAMReceipt enforces the strict receipt gate: only a complete
// catalog-driven receipt may be wired into a cluster. The receipt's contract
// assertion becomes spec.platform.gcp.iam on the Cluster, and a partial or
// blocked receipt describes a half-created installation that the platform
// must never accept. Legacy pre-catalog output files have no status field and
// are refused with the re-run hint.
func validateIAMReceipt(path string, receipt *iam.Receipt) error {
	switch receipt.Status {
	case iam.ReceiptComplete:
	case iam.ReceiptPartial, iam.ReceiptBlocked:
		return fmt.Errorf("IAM config %s is a %s receipt; a partial or blocked receipt cannot be wired into a cluster — re-run 'osd iam create <infra-id> --version <version>' (the run converges onto existing resources) and pass the resulting complete receipt", path, receipt.Status)
	case "":
		return fmt.Errorf("IAM config %s is not a receipt: it predates the catalog-driven flow or was not produced by 'osd iam create --version' — re-run 'osd iam create <infra-id> --version <version> --output-file %s' and pass the resulting receipt", path, path)
	default:
		return fmt.Errorf("IAM config %s has unknown receipt status %q", path, receipt.Status)
	}
	if receipt.ContractName == "" || receipt.ContractUID == "" || receipt.ContractDigest == "" || receipt.PlanFingerprint == "" {
		return fmt.Errorf("IAM config %s is missing contract pinning (contractName, contractUid, contractDigest or planFingerprint); regenerate it with 'osd iam create <infra-id> --version <version>'", path)
	}
	if receipt.Plan == nil {
		return fmt.Errorf("IAM config %s is missing the rendered plan; regenerate it with 'osd iam create <infra-id> --version <version>'", path)
	}
	return nil
}

func validatePayloadInputs(projectID, region string, iamOutput *iam.Receipt, netOutput *network.CreateOutput) error {
	if projectID == "" {
		return fmt.Errorf("IAM config missing required field: projectId")
	}
	if region == "" {
		return fmt.Errorf("missing required field: region")
	}
	if iamOutput.ProjectNumber == "" {
		return fmt.Errorf("IAM config missing required field: projectNumber")
	}
	if iamOutput.WorkloadIdentityPool.PoolID == "" {
		return fmt.Errorf("IAM config missing required field: workloadIdentityPool.poolId")
	}
	if iamOutput.WorkloadIdentityPool.ProviderID == "" {
		return fmt.Errorf("IAM config missing required field: workloadIdentityPool.providerId")
	}
	requiredSAs := []string{"ctrlplane-op", "nodepool-mgmt", "cloud-controller", "gcp-pd-csi", "image-registry", "cloud-network"}
	for _, sa := range requiredSAs {
		if iamOutput.ServiceAccounts[sa] == "" {
			return fmt.Errorf("IAM config missing required service account: %s", sa)
		}
	}
	if netOutput.NetworkName == "" {
		return fmt.Errorf("network config missing required field: networkName")
	}
	if netOutput.SubnetName == "" {
		return fmt.Errorf("network config missing required field: subnetName")
	}
	return nil
}

func assemblePayload(iamOutput *iam.Receipt, netOutput *network.CreateOutput, opts buildPayloadOptions) (*gcpv1.Cluster, error) {
	if err := validatePayloadInputs(opts.projectID, opts.region, iamOutput, netOutput); err != nil {
		return nil, err
	}

	// Ingress is opt-in via --enable-ingress. The receipt always carries the
	// ingress-op service account (the contract requires all components), so
	// its presence is not the capability signal: the payload carries
	// ingressEmail only when the flag is set. The field is immutable and
	// Ingress cannot be enabled after cluster creation.
	ingressEmail := ""
	if opts.enableIngress {
		ingressEmail = strings.TrimSpace(iamOutput.ServiceAccounts[iam.IngressServiceAccountName])
		if ingressEmail == "" {
			return nil, fmt.Errorf("IAM config missing required service account: %s (regenerate the receipt with 'osd iam create <infra-id> --version <version>')", iam.IngressServiceAccountName)
		}
	}

	issuerURL := opts.issuerURL()

	cluster := &gcpv1.Cluster{
		TypeMeta: metav1.TypeMeta{
			APIVersion: gcpv1.GroupVersion.String(),
			Kind:       "Cluster",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: opts.clusterName,
		},
		Spec: gcpv1.ClusterSpec{
			InfraID:   opts.infraID,
			IssuerURL: issuerURL,
			Platform: gcpv1.ClusterPlatformSpec{
				Type: "GCP",
				GCP: &gcpv1.GCPClusterPlatform{
					ProjectID:      opts.projectID,
					Region:         opts.region,
					Network:        netOutput.NetworkName,
					Subnet:         netOutput.SubnetName,
					EndpointAccess: opts.endpointAccess,
					WorkloadIdentity: gcpv1.WorkloadIdentitySpec{
						ProjectNumber: iamOutput.ProjectNumber,
						PoolID:        iamOutput.WorkloadIdentityPool.PoolID,
						ProviderID:    iamOutput.WorkloadIdentityPool.ProviderID,
						ServiceAccountsRef: &gcpv1.ServiceAccountsRef{
							ControlPlaneEmail:    iamOutput.ServiceAccounts["ctrlplane-op"],
							NodePoolEmail:        iamOutput.ServiceAccounts["nodepool-mgmt"],
							CloudControllerEmail: iamOutput.ServiceAccounts["cloud-controller"],
							StorageEmail:         iamOutput.ServiceAccounts["gcp-pd-csi"],
							ImageRegistryEmail:   iamOutput.ServiceAccounts["image-registry"],
							NetworkEmail:         iamOutput.ServiceAccounts["cloud-network"],
							IngressEmail:         ingressEmailRef(ingressEmail),
						},
					},
					// The receipt's contract assertion becomes the durable
					// authority on the Cluster: the platform receives the
					// pinned contract application with the create POST.
					IAM: &gcpv1.ClusterIAMSpec{
						WorkerServiceAccount: iamOutput.Plan.WorkerServiceAccount,
						TemplateApplications: []gcpv1.WIFConfigTemplateReference{{
							Name:   iamOutput.ContractName,
							UID:    iamOutput.ContractUID,
							Digest: iamOutput.ContractDigest,
						}},
					},
				},
			},
			Release: gcpv1.ClusterReleaseSpec{
				Version:      opts.version,
				ChannelGroup: opts.channelGroup,
			},
		},
	}

	return cluster, nil
}

// ingressEmailRef returns a pointer to email, or nil when email is empty, so the
// field is omitted from the payload and Ingress stays disabled.
func ingressEmailRef(email string) *string {
	if email == "" {
		return nil
	}
	return &email
}
