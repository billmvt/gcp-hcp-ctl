package cli

import (
	"fmt"
	"os"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newConfigCmd(effective *config.Config, configPath *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Display the CLI configuration",
		Long: `Display the effective CLI configuration after merging CLI flags,
environment variables, and the optional config file (~/.osd/config.yaml),
in that priority. The config file's path is shown above the settings when
it exists; a missing default file is silent, and a missing file given
explicitly with --config prints a warning to stderr. The command does not
create or update config files.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := *configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			}

			if cfgPath != "" {
				if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
					if *configPath != "" {
						if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Warning: config file %s does not exist.\n", cfgPath); err != nil {
							return err
						}
					}
					cfgPath = ""
				} else if err != nil {
					return fmt.Errorf("checking config file %s: %w", cfgPath, err)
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
	return cmd
}
