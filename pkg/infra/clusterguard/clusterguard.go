// Package clusterguard refuses infrastructure teardown while a cluster still
// uses it.
//
// The documented teardown order is cluster delete first, then iam destroy and
// network destroy: the control plane needs the installation's IAM and network
// to tear down its own resources. Cluster deletion is asynchronous, so the
// destroy commands ask the Platform API whether a cluster with the infra ID
// still exists (live or deleting) and refuse while one does. The check fails
// closed: when it cannot run, the destroy is refused unless the caller
// explicitly skips it.
package clusterguard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/auth"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/internal/access"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/meta"
)

// SkipFlag is the name of the flag that skips the check.
const SkipFlag = "skip-cluster-check"

// Lister is the slice of platformapi.ClusterInterface the check needs.
type Lister interface {
	List(ctx context.Context, namespace string) (*gcpv1.ClusterList, error)
	Namespace(projectID string) (string, error)
}

// Resolver resolves the regional Platform API endpoint from the effective
// configuration.
type Resolver interface {
	Region(context.Context, *config.Config) (discovery.RegionInfo, error)
}

// Guard checks, for one destroy command, that no cluster still uses the infra
// ID being torn down.
type Guard struct {
	// Effective is the resolved configuration (environment, region, endpoint).
	Effective *config.Config
	// Resolver discovers the Platform API endpoint when none is explicit.
	Resolver Resolver
	// Resources names what the command destroys, e.g. "IAM" or "network",
	// for the refusal and warning messages.
	Resources string
	// Match reports whether a cluster uses what the command destroys. Nil
	// matches on the infra ID (MatchInfraID).
	Match func(c *gcpv1.Cluster, infraID string) bool
}

// MatchInfraID matches a cluster whose spec.infraID is infraID.
func MatchInfraID(c *gcpv1.Cluster, infraID string) bool {
	return c.Spec.InfraID == infraID
}

// AddSkipFlag registers the --skip-cluster-check flag on a destroy command.
func AddSkipFlag(cmd *cobra.Command, skip *bool) {
	cmd.Flags().BoolVar(skip, SkipFlag, false, "Do not check whether a cluster still uses the infra ID (only when the platform API is unavailable and you have confirmed the cluster is gone)")
}

// Ensure refuses when a cluster still uses infraID in projectID, or when that
// cannot be confirmed. On a pass it prints the checked scope to errOut; with
// skip set it only prints a warning there.
func (g *Guard) Ensure(cmd *cobra.Command, projectID, infraID string, skip bool, errOut io.Writer) error {
	if skip {
		// The warning is the only signal that the check was skipped: refuse
		// rather than destroy silently when it cannot be written.
		if _, err := fmt.Fprintf(errOut, "Warning: --%s is set: not checking whether a cluster still uses infra ID %s. Destroying the %s of a cluster that still exists leaves its deletion stuck and orphans resources in the project; you are responsible for confirming the cluster is gone.\n",
			SkipFlag, infraID, g.Resources); err != nil {
			return fmt.Errorf("writing the --%s warning: %w", SkipFlag, err)
		}
		return nil
	}
	clusters, err := g.clusters(cmd, projectID)
	if err == nil {
		match := g.Match
		if match == nil {
			match = MatchInfraID
		}
		err = Check(cmd.Context(), clusters, projectID, func(c *gcpv1.Cluster) bool { return match(c, infraID) })
	}
	if err == nil {
		// The check only covers one region: say which, so a pass under a
		// wrong-region configuration is not silent. Like the skip warning,
		// refuse rather than destroy when it cannot be written.
		if _, err := fmt.Fprintf(errOut, "No cluster using infra ID %s found in project %s (checked %s). Only that region is checked: if the cluster was created in another region, confirm it is gone there first.\n",
			infraID, projectID, g.scope(cmd)); err != nil {
			return fmt.Errorf("writing the cluster check result: %w", err)
		}
		return nil
	}
	var inUse *InUseError
	if errors.As(err, &inUse) {
		// Pin the suggested commands to the target this check used: a fresh
		// invocation would recompute project and region from its own flags,
		// environment and config.
		inUse.Target = g.target(cmd, projectID)
		return err
	}
	return fmt.Errorf("cannot confirm that no cluster still uses infra ID %s: %w\n\nThe control plane needs this %s to tear down its own resources, so it is not destroyed without this check. If the platform API is unavailable and you have confirmed the cluster is gone, re-run with --%s",
		infraID, err, g.Resources, SkipFlag)
}

// clusters returns the Platform API cluster client for the project, resolved
// the same way iam create, verify and update resolve it: an explicit
// --api-endpoint wins, otherwise regional discovery provides the endpoint.
func (g *Guard) clusters(cmd *cobra.Command, projectID string) (Lister, error) {
	if platform := access.Client(cmd); platform != nil {
		return platform.Clusters(), nil
	}
	endpoint, _ := cmd.Flags().GetString("api-endpoint")
	if strings.TrimSpace(endpoint) == "" {
		info, err := g.Resolver.Region(cmd.Context(), g.Effective)
		if err != nil {
			return nil, err
		}
		endpoint = info.PlatformAPIEndpoint
	}
	if strings.TrimSpace(endpoint) == "" {
		return nil, discovery.EndpointRequiredError(discovery.KindAPI, g.Effective.Environment)
	}
	platform, err := platformapi.NewClient(endpoint, projectID, auth.NewTokenSource(auth.PlatformAPIAudience))
	if err != nil {
		return nil, err
	}
	return platform.Clusters(), nil
}

// scope names what the check covered: the environment and region discovery
// used, or the explicit endpoint. The endpoint itself is not printed.
func (g *Guard) scope(cmd *cobra.Command) string {
	if g.explicitEndpoint(cmd) {
		return "the configured platform API endpoint"
	}
	return g.Effective.Environment + "/" + g.Effective.Region
}

func (g *Guard) explicitEndpoint(cmd *cobra.Command) bool {
	endpoint, _ := cmd.Flags().GetString("api-endpoint")
	return strings.TrimSpace(endpoint) != "" || g.Effective.APIEndpoint != ""
}

func (g *Guard) target(cmd *cobra.Command, projectID string) Target {
	return NewTarget(projectID, g.Effective.Environment, g.Effective.Region, g.explicitEndpoint(cmd))
}

// Target is the project and Platform API target a cluster command must use
// to reach the same cluster as the command that suggests it.
type Target struct {
	// Flags pins the project and, when discovery chose the endpoint, the
	// environment and region, e.g. "--project p --region us-east1".
	Flags string
	// SameEndpoint is set when an explicit endpoint was used; it is not
	// printed, so the user is told to reuse it.
	SameEndpoint bool
}

// NewTarget builds the target for a project reached through an explicit
// endpoint or through discovery of environment and region. Production is
// left out: the environment flag is hidden and end users only use the
// default.
func NewTarget(projectID, environment, region string, explicitEndpoint bool) Target {
	flags := "--project " + projectID
	if explicitEndpoint {
		return Target{Flags: flags, SameEndpoint: true}
	}
	if !config.IsProductionEnvironment(environment) {
		flags += " --env " + environment
	}
	if region != "" {
		flags += " --region " + region
	}
	return Target{Flags: flags}
}

// Command appends the target flags to a cluster command.
func (t Target) Command(command string) string {
	if t.Flags == "" {
		return command
	}
	return command + " " + t.Flags
}

// Note is the sentence suffix telling the user to reuse an unprinted
// explicit endpoint, or "".
func (t Target) Note() string {
	if !t.SameEndpoint {
		return ""
	}
	return ", using the same platform API endpoint as this command"
}

// Check returns an *InUseError when a cluster in the project matches, live or
// deleting, and any other error when the project's clusters cannot be listed
// completely.
func Check(ctx context.Context, clusters Lister, projectID string, matches func(*gcpv1.Cluster) bool) error {
	namespace, err := clusters.Namespace(projectID)
	if err != nil {
		return err
	}
	list, err := clusters.List(ctx, namespace)
	if err != nil {
		return fmt.Errorf("listing clusters in project %s: %w", projectID, err)
	}
	if list.Continue != "" {
		return fmt.Errorf("listing clusters in project %s: the platform API returned a partial list", projectID)
	}
	for i := range list.Items {
		if matches(&list.Items[i]) {
			return &InUseError{Cluster: &list.Items[i]}
		}
	}
	return nil
}

// InUseError reports a cluster that still uses the infra ID.
type InUseError struct {
	Cluster *gcpv1.Cluster
	// Target pins the suggested cluster commands to the checked target.
	Target Target
}

func (e *InUseError) Error() string {
	c := e.Cluster
	if c.DeletionTimestamp != nil {
		state := fmt.Sprintf("is still being deleted (requested %s)", c.DeletionTimestamp.UTC().Format(time.RFC3339))
		if progress := deletionProgress(c); progress != "" {
			state += ": " + progress
		}
		return fmt.Sprintf("cluster %s (%s) %s\n\nIts control plane needs this infrastructure to finish tearing down. Run this command again once '%s' reports the cluster is not found%s",
			c.Name, identity(c), state, e.Target.Command("osd cluster get "+c.Name), e.Target.Note())
	}
	// No runnable delete is suggested: the matched cluster may not belong to
	// the installation being retired (a shared network), and a copied
	// confirmed delete could reach a same-named cluster elsewhere.
	return fmt.Sprintf("cluster %s (%s) still exists\n\nIts control plane needs this infrastructure to tear down its own resources. If the cluster is meant to be torn down, delete it first, then run this command again once '%s' reports the cluster is not found%s",
		c.Name, identity(c), e.Target.Command("osd cluster get "+c.Name), e.Target.Note())
}

// identity names what ties the cluster to the infrastructure: its infra ID
// and, when set, its VPC network.
func identity(c *gcpv1.Cluster) string {
	id := "infra ID " + c.Spec.InfraID
	if gcp := c.Spec.Platform.GCP; gcp != nil && gcp.Network != "" {
		id += ", network " + gcp.Network
	}
	return id
}

// deletionProgress mirrors the "Deleting" detail osd cluster get shows: the
// DeletionProgressing message, or its reason when there is no message.
func deletionProgress(c *gcpv1.Cluster) string {
	deletion := meta.FindStatusCondition(c.Status.Conditions, "DeletionProgressing")
	if deletion == nil {
		return ""
	}
	if deletion.Message != "" {
		return deletion.Message
	}
	return deletion.Reason
}
