// Package config loads and resolves osd CLI configuration from its file,
// environment variables, and flags.
package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultEnvironment is the environment selected when no flag, environment
// variable, or config file value supplies one and no explicit platform API
// endpoint bypasses discovery. It is applied as the final fallback in Resolve,
// never as the flag's default value: a non-empty pflag default would always win
// the merge and mask the environment variable and the config file.
const DefaultEnvironment = "production"

// IsProductionEnvironment recognizes production aliases and the default when
// endpoint overrides leave the environment unset.
func IsProductionEnvironment(environment string) bool {
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "", "production", "prod", "prd":
		return true
	default:
		return false
	}
}

// Config holds CLI settings from a source or the resolved effective values.
// omitempty keeps unset fields out of marshaled output (e.g. `osd config`);
// it does not affect loading.
type Config struct {
	Project     string `yaml:"project,omitempty"`
	Region      string `yaml:"region,omitempty"`
	Environment string `yaml:"environment,omitempty"`
	Output      string `yaml:"output,omitempty"`
	Verbosity   int    `yaml:"verbosity,omitempty"`
	// verbositySet distinguishes an explicit zero environment value from absence.
	verbositySet bool
	// APIEndpoint / OIDCEndpoint are explicit overrides from flags, environment
	// variables, or the config file. They take precedence over discovery.
	APIEndpoint  string `yaml:"api_endpoint,omitempty"`
	OIDCEndpoint string `yaml:"oidc_endpoint,omitempty"`
	// UpdateCheck enables or disables the once-daily outdated-version check.
	// nil leaves the check enabled, the default.
	UpdateCheck *bool `yaml:"update_check,omitempty"`
}

// UnmarshalYAML accepts "env" as an alias for the "environment" key so the
// config file matches the CLI's --env/--environment flag aliasing. The canonical
// "environment" key wins if both are present.
func (c *Config) UnmarshalYAML(value *yaml.Node) error {
	// yaml.v3 otherwise coerces fractional numbers into ints. Decode the field's
	// node separately to validate its type, including values inherited by merges.
	var verbosity struct {
		Value yaml.Node `yaml:"verbosity"`
	}
	if err := value.Decode(&verbosity); err != nil {
		return err
	}
	node := &verbosity.Value
	for node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Kind != 0 && node.Tag != "!!int" {
		return fmt.Errorf("verbosity must be a nonnegative integer")
	}
	// rawConfig avoids infinite recursion back into this method; the inline
	// embed pulls in every canonical field, and Env captures the alias key.
	type rawConfig Config
	aux := struct {
		rawConfig `yaml:",inline"`
		Env       string `yaml:"env"`
	}{}
	if err := value.Decode(&aux); err != nil {
		return err
	}
	if aux.Verbosity < 0 {
		return fmt.Errorf("verbosity must be a nonnegative integer")
	}
	*c = Config(aux.rawConfig)
	if c.Environment == "" {
		c.Environment = aux.Env
	}
	return nil
}

// DefaultConfigDir returns ~/.osd for configuration, the update-check cache,
// and companion sessions. Legacy directories do not affect this default. It
// returns an empty string when the home directory cannot be resolved; callers
// that cannot degrade gracefully use RequireConfigDir instead.
func DefaultConfigDir() string {
	dir, _ := RequireConfigDir()
	return dir
}

// RequireConfigDir is DefaultConfigDir for callers that persist data under the
// config directory: it returns an error instead of an empty path, which those
// callers would otherwise join into a path relative to the working directory.
func RequireConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolving the config directory: %w", err)
	}
	return filepath.Join(home, ".osd"), nil
}

// DefaultConfigPath returns the default config file path.
func DefaultConfigPath() string {
	dir := DefaultConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "config.yaml")
}

// Load reads configuration from the given path. If the file does not exist,
// it returns an empty Config without error. Returns an error only if the file
// exists but cannot be parsed.
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultConfigPath()
	}
	if path == "" {
		return &Config{}, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &Config{}, nil
		}
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}

	return &cfg, nil
}

// WarnIfMissing writes a warning to w when an explicitly selected config file
// does not exist. Loading tolerates a missing file — settings fall back to
// flags, environment variables, and defaults — so a typo'd path would
// otherwise go unnoticed. An empty path (the optional default) stays silent.
func WarnIfMissing(path string, w io.Writer) {
	if path == "" {
		return
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		fmt.Fprintf(w, "Warning: config file %s does not exist.\n", path)
	}
}

// FromEnvironment reads the supported CLI environment variables. OSD_*
// variables are preferred, falling back to the legacy GCPHCPCTL_*
// equivalents when the new variable is unset; the new name wins when both
// are set. Passing the lookup function keeps environment reads separate from
// the precedence rules.
func FromEnvironment(getenv func(string) string) (Config, error) {
	cfg := Config{
		Project:      envValue(getenv, "PROJECT"),
		Region:       envValue(getenv, "REGION"),
		Environment:  envValue(getenv, "ENVIRONMENT"),
		APIEndpoint:  envValue(getenv, "API_ENDPOINT"),
		OIDCEndpoint: envValue(getenv, "OIDC_ENDPOINT"),
	}
	if value := envValue(getenv, "VERBOSITY"); value != "" {
		verbosity, err := strconv.Atoi(value)
		if err != nil || verbosity < 0 {
			// Atoi's error includes the raw value, which could be a secret.
			return Config{}, fmt.Errorf("OSD_VERBOSITY must be a nonnegative integer")
		}
		cfg.Verbosity = verbosity
		cfg.verbositySet = true
	}
	if value := envValue(getenv, "UPDATE_CHECK"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return Config{}, fmt.Errorf("OSD_UPDATE_CHECK must be a boolean")
		}
		cfg.UpdateCheck = &enabled
	}
	return cfg, nil
}

// envValue reads the OSD_<suffix> variable through the lookup function with a
// fallback to its legacy GCPHCPCTL_<suffix> equivalent.
func envValue(getenv func(string) string, suffix string) string {
	return firstNonEmpty(getenv("OSD_"+suffix), getenv("GCPHCPCTL_"+suffix))
}

// EnvValue returns the value of the OSD_<suffix> environment variable,
// falling back to the legacy GCPHCPCTL_<suffix> equivalent when the new
// variable is unset (the new name wins when both are set).
func EnvValue(suffix string) string {
	return firstNonEmpty(os.Getenv("OSD_"+suffix), os.Getenv("GCPHCPCTL_"+suffix))
}

// Resolve merges CLI flags, environment variables, and the config file in
// descending priority. Empty strings are absent, except an explicitly set output
// flag (including an empty value). An explicitly set verbosity flag or environment
// value takes precedence even when zero.
func Resolve(flags, environment, file Config, outputFlagSet, verbosityFlagSet bool) Config {
	apiEndpoint := firstNonEmpty(flags.APIEndpoint, environment.APIEndpoint, file.APIEndpoint)
	environmentValue := firstNonEmpty(flags.Environment, environment.Environment, file.Environment)
	// An explicit API endpoint bypasses discovery, so the environment default
	// would only add an unnecessary manifest fetch. Preserve the released
	// behavior for explicit-endpoint users; region and OIDC discovery still work
	// when no API endpoint is supplied.
	if environmentValue == "" && apiEndpoint == "" {
		environmentValue = DefaultEnvironment
	}
	resolved := Config{
		Project:      firstNonEmpty(flags.Project, environment.Project, file.Project),
		Region:       firstNonEmpty(flags.Region, environment.Region, file.Region),
		Environment:  environmentValue,
		APIEndpoint:  apiEndpoint,
		OIDCEndpoint: firstNonEmpty(flags.OIDCEndpoint, environment.OIDCEndpoint, file.OIDCEndpoint),
		Output:       firstNonEmpty(file.Output, "text"),
		Verbosity:    file.Verbosity,
		UpdateCheck:  file.UpdateCheck,
	}
	if environment.UpdateCheck != nil {
		resolved.UpdateCheck = environment.UpdateCheck
	}
	if environment.Output != "" {
		resolved.Output = environment.Output
	}
	if outputFlagSet {
		resolved.Output = flags.Output
	}
	if environment.verbositySet {
		resolved.Verbosity = environment.Verbosity
	}
	if verbosityFlagSet {
		resolved.Verbosity = flags.Verbosity
	}
	return resolved
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
