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
		Short: "Show effective configuration",
		Long: `Show the current CLI settings without changing or saving them.

Command flags override environment variables. Environment variables override
values in the optional configuration file. Otherwise, built-in defaults apply.

The default configuration file is ~/.osd/config.yaml.
Use --config to read a different file.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfgPath := *configPath
			if cfgPath == "" {
				cfgPath = config.DefaultConfigPath()
			}

			if cfgPath != "" {
				if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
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
