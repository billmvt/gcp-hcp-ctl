package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newConfigCmd(effective *config.Config, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Display or change the CLI configuration",
		Long: `Display the effective CLI configuration after merging CLI flags,
environment variables, and the optional config file (~/.osd/config.yaml),
in that priority. The config file's path is shown above the settings when
it exists; a missing default file is silent, and a missing file given
explicitly with --config prints a warning to stderr.

Global flags such as --project and --region apply only to the command they
are passed to, so 'osd config --project <id>' shows the override without
saving it. Use 'osd config set' and 'osd config unset' to change the config
file.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := *configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			}

			// Show the header only when the file exists; loadConfig already
			// warned on stderr for a missing explicit --config path.
			if cfgPath != "" {
				if _, err := os.Stat(cfgPath); err != nil {
					cfgPath = ""
				}
			}

			// Print the effective config as YAML, keyed the same way as config.yaml
			// (and the OSD_* vars). Marshaling the struct keeps this in step
			// with Config automatically; omitempty hides unset fields.
			out, err := yaml.Marshal(effective)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			if cfgPath != "" {
				if _, err := fmt.Fprintf(w, "config file: %s\n\n", cfgPath); err != nil {
					return err
				}
			}
			_, err = w.Write(out)
			return err
		},
	}
	cmd.AddCommand(newConfigSetCmd(configPath), newConfigUnsetCmd(configPath))
	return cmd
}

func newConfigSetCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Save a setting to the config file",
		Long: `Save a setting to the config file (~/.osd/config.yaml, or the file given
with --config), creating the file when it does not exist. Comments and
other settings in the file are preserved.

Valid keys: ` + strings.Join(config.SettableKeys(), ", ") + `.

Environment variables (OSD_*) and flags still take priority over the saved
value; a warning is printed when an environment variable overrides it.`,
		Example: `  osd config set project my-project
  osd config set region us-central1`,
		Args: cobra.ExactArgs(2),
		// Skip the root hook: writing the file must not depend on the current
		// file or environment being valid, so a bad value can be corrected.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		ValidArgsFunction: completeConfigSet,
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := config.Set(*configPath, args[0], args[1])
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Updated %s in %s.\n", key, displayConfigPath(*configPath)); err != nil {
				return err
			}
			return warnEnvOverride(cmd, key)
		},
	}
}

func newConfigUnsetCmd(configPath *string) *cobra.Command {
	return &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove a setting from the config file",
		Long: `Remove a setting from the config file (~/.osd/config.yaml, or the file
given with --config). Comments and other settings in the file are preserved.

Valid keys: ` + strings.Join(config.SettableKeys(), ", ") + `.`,
		Example: `  osd config unset region`,
		Args:    cobra.ExactArgs(1),
		// Skip the root hook, as for set.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		ValidArgsFunction: completeConfigUnset,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := config.Unset(*configPath, args[0])
			if err != nil {
				return err
			}
			key, path := result.Key, displayConfigPath(*configPath)
			var message string
			switch {
			case result.Removed:
				message = fmt.Sprintf("Removed %s from %s.\n", key, path)
			case result.Inherited != "":
				message = fmt.Sprintf("%s has no direct entry in %s.\n", key, path)
			default:
				message = fmt.Sprintf("%s is not set in %s.\n", key, path)
			}
			if _, err := fmt.Fprint(cmd.OutOrStdout(), message); err != nil {
				return err
			}
			if result.Inherited != "" {
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s is still set to %q through a YAML merge key (<<) in %s; edit the file to remove it.\n", key, result.Inherited, path); err != nil {
					if result.Removed {
						return fmt.Errorf("config file updated, but writing the merge key warning failed: %w", err)
					}
					return fmt.Errorf("writing the merge key warning failed: %w", err)
				}
			}
			if !result.Removed {
				return nil
			}
			return warnEnvOverride(cmd, key)
		},
	}
}

// displayConfigPath returns the path config.Set and config.Unset write to.
func displayConfigPath(configPath string) string {
	if configPath != "" {
		return configPath
	}
	return config.DefaultConfigPath()
}

// warnEnvOverride runs after the config file has changed; a failure to write
// the warning does not undo the change.
func warnEnvOverride(cmd *cobra.Command, key string) error {
	name := config.EnvOverride(key, os.Getenv)
	if name == "" {
		return nil
	}
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s is set and overrides the config file value.\n", name); err != nil {
		return fmt.Errorf("config file updated, but writing the %s override warning failed: %w", name, err)
	}
	return nil
}

func completeConfigSet(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	switch len(args) {
	case 0:
		return config.SettableKeys(), cobra.ShellCompDirectiveNoFileComp
	case 1:
		switch args[0] {
		case "output":
			return []string{"text", "json", "yaml"}, cobra.ShellCompDirectiveNoFileComp
		case "update_check":
			return []string{"true", "false"}, cobra.ShellCompDirectiveNoFileComp
		}
	}
	return nil, cobra.ShellCompDirectiveNoFileComp
}

func completeConfigUnset(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) == 0 {
		return config.SettableKeys(), cobra.ShellCompDirectiveNoFileComp
	}
	return nil, cobra.ShellCompDirectiveNoFileComp
}
