package nodepool

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/auth"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/discovery"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/output"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/platformapi"
	gcpv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type contextKey string

const clientKey contextKey = "platform-api-client"

// NewNodePoolCmd returns the "nodepool" command group. effective carries the
// resolved configuration (including the discovered platform API endpoint),
// populated by the root command's PersistentPreRunE before any subcommand runs.
func NewNodePoolCmd(effective *config.Config) *cobra.Command {
	var npCmd *cobra.Command
	npCmd = &cobra.Command{
		Use:          "nodepool",
		Short:        "Manage nodepools",
		Long:         `Create, get, list, delete, scale, and upgrade nodepools via the platform API server.`,
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if parent := npCmd.Parent(); parent != nil && parent.PersistentPreRunE != nil {
				if err := parent.PersistentPreRunE(cmd, args); err != nil {
					return err
				}
			}
			// A create preview only needs the resolved flags/configuration, not
			// discovery, credentials, or a Platform API client.
			if cmd.Name() == "create" {
				dryRun, _ := cmd.Flags().GetBool("dry-run")
				if dryRun {
					if effective.Project == "" {
						return fmt.Errorf("project is required (set --project, OSD_PROJECT, or project in config)")
					}
					// Create has a local output flag that shadows the root flag.
					if !cmd.Flags().Changed("output") {
						return cmd.Flags().Lookup("output").Value.Set(effective.Output)
					}
					return nil
				}
			}
			info, err := discovery.NewResolver().Region(cmd.Context(), effective)
			if err != nil {
				return err
			}
			if info.PlatformAPIEndpoint == "" {
				return discovery.EndpointRequiredError(discovery.KindAPI, effective.Environment)
			}
			client, err := newClient(info.PlatformAPIEndpoint, effective.Project)
			if err != nil {
				return err
			}
			cmd.SetContext(context.WithValue(cmd.Context(), clientKey, client))
			return nil
		},
	}

	npCmd.AddCommand(newCreateCmd())
	npCmd.AddCommand(newGetCmd())
	npCmd.AddCommand(newListCmd())
	npCmd.AddCommand(newDeleteCmd())
	npCmd.AddCommand(newScaleCmd())
	npCmd.AddCommand(newUpgradeCmd())

	return npCmd
}

func newClient(apiEndpoint, project string) (*platformapi.Client, error) {
	return platformapi.NewClient(apiEndpoint, project, auth.NewTokenSource(auth.PlatformAPIAudience))
}

func clientFromCmd(cmd *cobra.Command) *platformapi.Client {
	client, ok := cmd.Context().Value(clientKey).(*platformapi.Client)
	if !ok {
		panic("bug: clientFromCmd called before PersistentPreRunE set the platform API client")
	}
	return client
}

// fetchNodePools retrieves nodepools, optionally filtered by cluster name.
// It fetches the full namespace list in a single call (no continue-token
// pagination), which is sufficient for the per-project scale of the platform API.
func fetchNodePools(ctx context.Context, client *platformapi.Client, clusterName string) ([]gcpv1.NodePool, error) {
	list, err := client.NodePools().List(ctx, client.Namespace())
	if err != nil {
		return nil, fmt.Errorf("listing nodepools: %w", err)
	}
	return filterNodePoolsByCluster(list.Items, clusterName), nil
}

// truncateString truncates a string to maxRunes Unicode code points.
// Uses rune-based slicing to avoid splitting multi-byte UTF-8 characters.
func truncateString(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

// filterNodePoolsByCluster returns pools whose Spec.ClusterID matches
// clusterName. An empty clusterName returns all pools unchanged.
func filterNodePoolsByCluster(pools []gcpv1.NodePool, clusterName string) []gcpv1.NodePool {
	if clusterName == "" {
		return pools
	}
	filtered := make([]gcpv1.NodePool, 0, len(pools))
	for _, np := range pools {
		if np.Spec.ClusterID == clusterName {
			filtered = append(filtered, np)
		}
	}
	return filtered
}

func printNodePool(w io.Writer, np *gcpv1.NodePool, parentInfraID string, format string) error {
	switch output.ParseFormat(format) {
	case output.FormatJSON:
		return output.PrintJSON(w, np)
	case output.FormatYAML:
		return output.PrintYAML(w, np)
	default:
	}

	bw := bufio.NewWriter(w)

	fmt.Fprintf(bw, "Name:            %s\n", np.Name)
	fmt.Fprintf(bw, "ID:              %s\n", np.UID)
	fmt.Fprintf(bw, "Cluster:         %s\n", np.Spec.ClusterID)
	if parentInfraID != "" {
		fmt.Fprintf(bw, "Infra ID:        %s\n", parentInfraID)
	}
	fmt.Fprintf(bw, "Generation:      %d\n", np.Generation)
	if np.Spec.NodeCount != nil {
		fmt.Fprintf(bw, "Replicas:        %d\n", *np.Spec.NodeCount)
	}
	if np.Spec.Platform.GCP != nil {
		if np.Spec.Platform.GCP.MachineType != "" {
			fmt.Fprintf(bw, "Instance:        %s\n", np.Spec.Platform.GCP.MachineType)
		}
		if np.Spec.Platform.GCP.DiskSizeGB > 0 {
			fmt.Fprintf(bw, "Disk Size:       %d GB\n", np.Spec.Platform.GCP.DiskSizeGB)
		}
		if np.Spec.Platform.GCP.DiskType != "" {
			fmt.Fprintf(bw, "Disk Type:       %s\n", np.Spec.Platform.GCP.DiskType)
		}
		if np.Spec.Platform.GCP.Zone != "" {
			fmt.Fprintf(bw, "Zone:            %s\n", np.Spec.Platform.GCP.Zone)
		}
	}
	if np.Spec.Release.Version != "" {
		fmt.Fprintf(bw, "Target Version:  %s\n", np.Spec.Release.Version)
	}
	if np.Status.Version != "" {
		fmt.Fprintf(bw, "Current Version: %s\n", np.Status.Version)
	}
	fmt.Fprintf(bw, "Status:          %s\n", nodePoolStatusDetail(np))
	if !np.CreationTimestamp.IsZero() {
		fmt.Fprintf(bw, "Created:         %s (%s)\n",
			np.CreationTimestamp.UTC().Format(time.RFC3339),
			output.Age(np.CreationTimestamp.UTC().Format(time.RFC3339)))
	}

	if np.DeletionTimestamp != nil {
		fmt.Fprintf(bw, "Deleted:         %s (%s)\n",
			np.DeletionTimestamp.UTC().Format(time.RFC3339),
			output.Age(np.DeletionTimestamp.UTC().Format(time.RFC3339)))
	}

	if len(np.Status.Conditions) > 0 {
		fmt.Fprintln(bw, "\nConditions:")
		t := output.NewTable(bw, "TYPE", "STATUS", "REASON", "MESSAGE", "LAST TRANSITION")
		for _, cond := range np.Status.Conditions {
			msg := truncateString(cond.Message, 80)
			t.AddRow(
				cond.Type,
				string(cond.Status),
				cond.Reason,
				msg,
				cond.LastTransitionTime.UTC().Format(time.RFC3339),
			)
		}
		if err := t.Flush(); err != nil {
			return err
		}
	}

	return bw.Flush()
}

// fetchParentInfraID returns the infra ID of the nodepool's parent cluster for
// text rendering; JSON and YAML output the raw object and skip the lookup
// entirely. A parent cluster that no longer exists (a nodepool can briefly
// outlive its cluster during cascading deletion) omits the Infra ID line;
// other lookup failures warn but do not prevent rendering the nodepool.
func fetchParentInfraID(ctx context.Context, client *platformapi.Client, np *gcpv1.NodePool, format string, errOut io.Writer) string {
	if output.ParseFormat(format) != output.FormatText {
		return ""
	}
	cluster, err := client.Clusters().Get(ctx, client.Namespace(), np.Spec.ClusterID)
	if err != nil {
		var httpErr *platformapi.HTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode() == http.StatusNotFound {
			return ""
		}
		fmt.Fprintf(errOut, "Warning: unable to look up parent cluster %q: %v\n", np.Spec.ClusterID, err)
		return ""
	}
	return cluster.Spec.InfraID
}

// nodePoolStatus returns a short human-friendly phase for table/list output.
func nodePoolStatus(np *gcpv1.NodePool) string {
	phase, _ := deriveNodePoolStatus(np)
	return phase
}

// nodePoolStatusDetail returns a phase with parenthetical explanation for get output.
func nodePoolStatusDetail(np *gcpv1.NodePool) string {
	phase, detail := deriveNodePoolStatus(np)
	if detail == "" {
		return phase
	}
	return fmt.Sprintf("%s (%s)", phase, detail)
}

func deriveNodePoolStatus(np *gcpv1.NodePool) (phase, detail string) {
	return deriveStatusFromConditions(
		np.Status.Conditions,
		np.DeletionTimestamp,
		np.Generation,
		"NodePoolAvailable",
		"NodePoolHealthy",
	)
}

// deriveStatusFromConditions is a shared helper for deriving
// Ready/Progressing/Degraded status from availability and health conditions.
// Used by both cluster and nodepool.
//
// Gecko's conditions have no "sticky"/last-known-good signal, so an
// availability condition that is merely False can't be distinguished from a
// resource that's still provisioning normally (e.g. a brand-new nodepool
// whose ManifestWork hasn't been applied yet also reports
// NodePoolAvailable=False) - that state is reported as "Progressing", not
// "Degraded".
//
// Health is only checked once availability is confirmed True. Health is
// meant to answer "did it stay up correctly after coming up" - it's a
// signal layered on top of availability, not a substitute for it. If health
// were checked before availability, a False health reading during normal
// bring-up (before Available ever went True) would be indistinguishable
// from a real post-availability regression, since nothing is up yet in
// either case. Gating health behind a confirmed Available=True is what
// makes Healthy=False -> Degraded a trustworthy signal instead of a false
// alarm during routine bring-up.
func deriveStatusFromConditions(
	conditions []metav1.Condition,
	deletionTimestamp *metav1.Time,
	generation int64,
	availableConditionType string,
	healthyConditionType string, // empty string if no health condition
) (phase, detail string) {
	if deletionTimestamp != nil {
		if deletion := meta.FindStatusCondition(conditions, "DeletionProgressing"); deletion != nil {
			if deletion.Message != "" {
				return "Deleting", deletion.Message
			}
			return "Deleting", deletion.Reason
		}
		return "Deleting", ""
	}
	if len(conditions) == 0 {
		return "Pending", ""
	}

	available := meta.FindStatusCondition(conditions, availableConditionType)
	if available == nil || available.Status != metav1.ConditionTrue {
		return "Progressing", conditionSummary(available, generation)
	}

	// Available is confirmed True.
	if healthyConditionType == "" {
		return "Ready", ""
	}
	healthy := meta.FindStatusCondition(conditions, healthyConditionType)
	switch {
	case healthy != nil && healthy.Status == metav1.ConditionTrue:
		return "Ready", ""
	case healthy != nil && healthy.Status == metav1.ConditionFalse:
		return "Degraded", conditionSummary(healthy, generation)
	default:
		// Health hasn't reported yet or is still Unknown - no confirmed
		// problem, so keep showing Progressing.
		return "Progressing", conditionSummary(available, generation)
	}
}

func conditionSummary(cond *metav1.Condition, generation int64) string {
	if cond == nil {
		return ""
	}
	if cond.ObservedGeneration < generation && cond.ObservedGeneration > 0 {
		return fmt.Sprintf("controller reconciling generation %d", generation)
	}

	if cond.Message != "" {
		return truncateString(cond.Message, 60)
	}
	return cond.Reason
}

func observedVersion(np *gcpv1.NodePool) string {
	if np.Status.Version != "" {
		return np.Status.Version
	}
	return "<unknown>"
}

// targetVersion describes a requested upgrade, including a rollout that has
// reached the desired version but is still waiting for healthy completion.
func targetVersion(np *gcpv1.NodePool) string {
	desired := np.Spec.Release.Version
	if np.Status.Version == "" || desired == "" {
		return "-"
	}
	if desired != np.Status.Version ||
		meta.IsStatusConditionTrue(np.Status.Conditions, "NodePoolUpgradeProgressing") {
		return desired
	}
	return "-"
}

func nodeCount(np *gcpv1.NodePool) string {
	if np.Spec.NodeCount != nil {
		return fmt.Sprintf("%d", *np.Spec.NodeCount)
	}
	return "-"
}

func machineType(np *gcpv1.NodePool) string {
	if np.Spec.Platform.GCP != nil && np.Spec.Platform.GCP.MachineType != "" {
		return np.Spec.Platform.GCP.MachineType
	}
	return "-"
}

// Match the platform API's zone validation rule before deriving a region.
var nodePoolZonePattern = regexp.MustCompile(`^[a-z]+(?:-[a-z0-9]+)*-[a-z]$`)

// regionFromZone derives the GCP region from the nodepool's zone. Zones are
// required and validated as "{region}-{zone}" (e.g. "us-central1-a"), so the
// region is the zone minus its last hyphen-separated segment. Returns "" when
// the zone is missing or malformed, mirroring how cluster list renders a
// missing region.
func regionFromZone(np *gcpv1.NodePool) string {
	zone := ""
	if np.Spec.Platform.GCP != nil {
		zone = np.Spec.Platform.GCP.Zone
	}
	if !nodePoolZonePattern.MatchString(zone) {
		return ""
	}
	if i := strings.LastIndex(zone, "-"); i > 0 {
		return zone[:i]
	}
	return ""
}
