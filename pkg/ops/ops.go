// Package ops implements the "ops" command subtree for operational debugging
// of GKE-hosted OpenShift clusters via Cloud Workflows.
//
// This package is self-contained so it can be extracted as a standalone plugin
// binary (osd-ops) without depending on the parent pkg/cli package.
package ops

import (
	"fmt"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/ops/companion"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/ops/pam"
	"github.com/openshift-online/gcp-hcp-ctl/pkg/ops/wf"

	"github.com/spf13/cobra"
)

// ValidateRequiredFlags validates that required persistent flags are set.
// Exported so that cmd/ops/main.go can call it from its own PersistentPreRunE.
// Cobra's help and shell completion commands are exempt: they never reach
// GCP and must work before a project and region are configured.
func ValidateRequiredFlags(cmd *cobra.Command) error {
	if isHelpOrCompletion(cmd) {
		return nil
	}
	project, _ := cmd.Flags().GetString("project")
	if project == "" {
		return fmt.Errorf("--project is required (or set OSD_PROJECT)")
	}
	region, _ := cmd.Flags().GetString("region")
	if region == "" {
		return fmt.Errorf("--region is required (or set OSD_REGION)")
	}
	return nil
}

// isHelpOrCompletion matches the commands Cobra adds itself: help, the
// hidden __complete requests a shell sends on every tab press, and the
// per-shell subcommands of cobra's completion command. The bare completion
// command has no Run and never reaches this hook; __completeNoDesc is an
// alias of __complete, so Name() reports __complete for both.
func isHelpOrCompletion(cmd *cobra.Command) bool {
	switch cmd.Name() {
	case "help", cobra.ShellCompRequestCmd:
		return true
	}
	return cmd.HasParent() && cmd.Parent().Name() == "completion"
}

// NewOpsCmd creates the ops command tree. It can be registered as a subcommand
// of the root osd command, or used as the root command of a standalone
// osd-ops plugin binary.
func NewOpsCmd() *cobra.Command {
	var opsCmd *cobra.Command
	opsCmd = &cobra.Command{
		Use:   "ops",
		Short: "Operational commands for cluster debugging and remediation",
		Long: `Operational commands for debugging, log analysis, and remediation
of GKE-hosted OpenShift control plane clusters.

Convenience commands (get, logs, describe) run Cloud Workflows under the hood.
Use 'ops wf' for direct workflow management.`,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			if parent := opsCmd.Parent(); parent != nil && parent.PersistentPreRunE != nil {
				if err := parent.PersistentPreRunE(cmd, args); err != nil {
					return err
				}
			}
			return ValidateRequiredFlags(cmd)
		},
	}
	cmd := opsCmd

	cmd.AddCommand(newGetCmd())
	cmd.AddCommand(newGeckoGetCmd())
	cmd.AddCommand(newGeckoDeleteCmd())
	cmd.AddCommand(newLogsCmd())
	cmd.AddCommand(newDescribeCmd())
	cmd.AddCommand(newDiagnoseCmd())
	cmd.AddCommand(newDeleteCmd())
	cmd.AddCommand(newExpandVolumeCmd())
	cmd.AddCommand(newEtcdCmd())
	cmd.AddCommand(newRolloutRestartCmd())
	cmd.AddCommand(wf.NewWfCmd())
	cmd.AddCommand(pam.NewPamCmd())
	cmd.AddCommand(companion.NewCompanionCmd())

	return cmd
}
