package update

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
)

// NewUpdateCmd returns the "update" command. currentVersion is the CLI's own
// build version, the value injected into pkg/cli at link time.
func NewUpdateCmd(currentVersion string) *cobra.Command {
	return newUpdateCmd(currentVersion, nil)
}

// newUpdateCmd builds the command with an injectable GitHub client for tests.
func newUpdateCmd(currentVersion string, client *Client) *cobra.Command {
	var checkOnly, assumeYes, force bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update osd to the latest GitHub release",
		Long: `Update osd to the latest GitHub release.

Downloads the release archive for the current platform, verifies it against
the release's SHA256SUMS file, and replaces the osd executable in
place. A confirmation is required unless --yes is passed.

A development build (version "dev" or a local git build) is only replaced
when --force is passed. The once-daily outdated-version warning can be
disabled with OSD_UPDATE_CHECK=false or the update_check config key.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if client == nil {
				client = NewClient()
			}
			out := cmd.OutOrStdout()
			release, err := client.LatestRelease(cmd.Context())
			if err != nil {
				return fmt.Errorf("checking the latest release: %w", err)
			}
			latest, ok := ParseVersion(release.TagName)
			if !ok {
				return fmt.Errorf("latest release tag %q is not a valid version", release.TagName)
			}
			if err := writef(out, "Current version: %s\n", displayVersion(currentVersion)); err != nil {
				return err
			}
			if err := writef(out, "Latest version:  %s\n", release.TagName); err != nil {
				return err
			}

			current, currentParsed := ParseVersion(currentVersion)
			if currentParsed && IsReleaseBuild(currentVersion) && current.Compare(latest) >= 0 {
				return writef(out, "Already up to date.\n")
			}
			if checkOnly {
				return writef(out, "Update available: %s -> %s\n", displayVersion(currentVersion), release.TagName)
			}
			if !IsReleaseBuild(currentVersion) && !force {
				return fmt.Errorf("refusing to replace development build %q; pass --force to update it anyway", currentVersion)
			}
			exe, err := currentExecutable()
			if err != nil {
				return err
			}
			if !assumeYes {
				confirmed, err := confirm(cmd, exe, release.TagName)
				if err != nil {
					return err
				}
				if !confirmed {
					return writef(out, "Update aborted.\n")
				}
			}
			if _, err := Install(cmd.Context(), release, &InstallOptions{
				Client:     client,
				Executable: exe,
				Stdout:     out,
			}); err != nil {
				return err
			}
			if err := writef(out, "Successfully updated to %s. Run 'osd version' to verify.\n", release.TagName); err != nil {
				return fmt.Errorf("updated to %s, but reporting the result failed: %w", release.TagName, err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&checkOnly, "check", false, "Only report whether an update is available")
	cmd.Flags().BoolVar(&assumeYes, "yes", false, "Update without confirmation")
	cmd.Flags().BoolVar(&force, "force", false, "Replace a development build")
	return cmd
}

func displayVersion(version string) string {
	if strings.TrimSpace(version) == "" {
		return "unknown"
	}
	return version
}

// confirm prompts on stdout and reads the answer from stdin. Anything other
// than y or yes declines, including a closed stdin; an input failure is
// returned to the caller instead of masquerading as a decline.
func confirm(cmd *cobra.Command, exe, latest string) (bool, error) {
	if err := writef(cmd.OutOrStdout(), "Replace %s with %s? [y/N]: ", exe, latest); err != nil {
		return false, err
	}
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}
