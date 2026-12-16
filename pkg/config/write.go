package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// setting describes a config file key that `osd config set` can change.
type setting struct {
	key string
	// hidden keeps keys whose flags are hidden out of help, completion, and
	// error messages; they remain settable.
	hidden bool
	// envSuffix names the OSD_<suffix> variable that overrides the key; empty
	// when no environment variable does.
	envSuffix string
	// normalize validates a value and returns its canonical form and YAML tag.
	normalize func(string) (string, string, error)
	// value reads the key from a loaded config; empty when unset.
	value func(Config) string
}

var settings = []setting{
	{key: "project", envSuffix: "PROJECT", normalize: stringValue, value: func(c Config) string { return c.Project }},
	{key: "region", envSuffix: "REGION", normalize: stringValue, value: func(c Config) string { return c.Region }},
	{key: "environment", hidden: true, envSuffix: "ENVIRONMENT", normalize: stringValue, value: func(c Config) string { return c.Environment }},
	{key: "output", normalize: outputValue, value: func(c Config) string { return c.Output }},
	{key: "verbosity", envSuffix: "VERBOSITY", normalize: verbosityValue, value: verbosityOf},
	{key: "api_endpoint", hidden: true, envSuffix: "API_ENDPOINT", normalize: stringValue, value: func(c Config) string { return c.APIEndpoint }},
	{key: "oidc_endpoint", hidden: true, envSuffix: "OIDC_ENDPOINT", normalize: stringValue, value: func(c Config) string { return c.OIDCEndpoint }},
	{key: "update_check", envSuffix: "UPDATE_CHECK", normalize: updateCheckValue, value: updateCheckOf},
}

// verbosityOf treats zero, the default, as unset.
func verbosityOf(c Config) string {
	if c.Verbosity == 0 {
		return ""
	}
	return strconv.Itoa(c.Verbosity)
}

func updateCheckOf(c Config) string {
	if c.UpdateCheck == nil {
		return ""
	}
	return strconv.FormatBool(*c.UpdateCheck)
}

// SettableKeys returns the config file keys that Set and Unset accept, except
// those backing hidden flags.
func SettableKeys() []string {
	var keys []string
	for _, s := range settings {
		if !s.hidden {
			keys = append(keys, s.key)
		}
	}
	return keys
}

func lookupSetting(key string) (setting, error) {
	// "env" mirrors the alias Load accepts.
	if key == "env" {
		key = "environment"
	}
	for _, s := range settings {
		if s.key == key {
			return s, nil
		}
	}
	return setting{}, fmt.Errorf("unknown config key %q (valid keys: %s)", key, strings.Join(SettableKeys(), ", "))
}

func stringValue(value string) (string, string, error) {
	return value, "!!str", nil
}

func outputValue(value string) (string, string, error) {
	// output.ParseFormat accepts any case.
	value = strings.ToLower(value)
	switch value {
	case "text", "json", "yaml":
		return value, "!!str", nil
	}
	return "", "", fmt.Errorf("output must be one of: text, json, yaml")
}

func verbosityValue(value string) (string, string, error) {
	verbosity, err := strconv.Atoi(value)
	if err != nil || verbosity < 0 {
		return "", "", fmt.Errorf("verbosity must be a nonnegative integer")
	}
	return strconv.Itoa(verbosity), "!!int", nil
}

func updateCheckValue(value string) (string, string, error) {
	enabled, err := strconv.ParseBool(value)
	if err != nil {
		return "", "", fmt.Errorf("update_check must be a boolean")
	}
	return strconv.FormatBool(enabled), "!!bool", nil
}

// EnvOverride returns the name of the environment variable that overrides key,
// or an empty string when none is set. The OSD_ name wins over its legacy
// GCPHCPCTL_ equivalent, matching FromEnvironment.
func EnvOverride(key string, getenv func(string) string) string {
	s, err := lookupSetting(key)
	if err != nil || s.envSuffix == "" {
		return ""
	}
	for _, name := range []string{"OSD_" + s.envSuffix, "GCPHCPCTL_" + s.envSuffix} {
		if getenv(name) != "" {
			return name
		}
	}
	return ""
}

// Set writes key with value to the config file at path (the default path when
// empty), creating the file and its directory when missing, and returns the
// canonical key it wrote. Comments, key order, and unrelated keys in an
// existing file are preserved.
func Set(path, key, value string) (string, error) {
	s, err := lookupSetting(key)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", fmt.Errorf("%s value must not be empty; use 'osd config unset %s' to remove it", s.key, s.key)
	}
	value, tag, err := s.normalize(value)
	if err != nil {
		return "", err
	}
	path, err = writablePath(path)
	if err != nil {
		return "", err
	}
	file, err := readConfigFile(path)
	if err != nil {
		return "", err
	}
	file.set(s.key, value, tag)
	return s.key, file.write(path)
}

// UnsetResult describes the outcome of Unset.
type UnsetResult struct {
	// Key is the canonical key, with the "env" alias resolved.
	Key string
	// Removed reports whether the file had a direct entry for the key.
	Removed bool
	// Inherited is the value that still applies after removal, inherited
	// through a YAML merge key; empty when the key no longer applies.
	Inherited string
}

// Unset removes the direct entries for key from the config file at path (the
// default path when empty). A missing file or key is left untouched. A value
// inherited through a YAML merge key is not removed; Unset reports it in the
// result so callers can tell the user the setting still applies.
func Unset(path, key string) (UnsetResult, error) {
	s, err := lookupSetting(key)
	if err != nil {
		return UnsetResult{}, err
	}
	path, err = writablePath(path)
	if err != nil {
		return UnsetResult{}, err
	}
	file, err := readConfigFile(path)
	if err != nil {
		return UnsetResult{}, err
	}
	result := UnsetResult{Key: s.key, Removed: file.removeFrom(0, s.key)}
	if file.doc != nil {
		// Every direct entry is gone, so only a merge key can still supply
		// a value.
		var remaining Config
		if err := file.doc.Decode(&remaining); err != nil {
			return UnsetResult{}, fmt.Errorf("parsing config %s: %w", path, err)
		}
		result.Inherited = s.value(remaining)
	}
	if result.Removed {
		if err := file.write(path); err != nil {
			return UnsetResult{}, err
		}
	}
	return result, nil
}

// writablePath resolves the default path and follows symlinks so the atomic
// rename replaces the target file rather than the link. A symlink to a missing
// target is rejected rather than replaced by a regular file.
func writablePath(path string) (string, error) {
	if path == "" {
		dir, err := RequireConfigDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(dir, "config.yaml")
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("resolving config %s: %w", path, err)
	}
	// Lstat describes the path itself, telling a missing file apart from a
	// symlink whose target is missing.
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("resolving config %s: %w", path, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		if err != nil {
			return "", fmt.Errorf("resolving config %s: %w", path, err)
		}
		return "", fmt.Errorf("config %s is a symlink to missing target %s", path, target)
	}
	return path, nil
}

// configFile is a parsed config file that can be edited without losing
// comments or keys the CLI does not know about.
type configFile struct {
	// raw holds the original bytes; a file with no YAML document (empty or
	// only comments) is appended to instead of re-encoded, so its comments
	// survive.
	raw         []byte
	hadDocument bool
	doc         *yaml.Node
	mode        fs.FileMode
}

func readConfigFile(path string) (*configFile, error) {
	file := &configFile{mode: 0o600}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}
	if err == nil {
		info, err := os.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("reading config %s: %w", path, err)
		}
		file.mode = info.Mode().Perm()
	}
	file.raw = data

	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing config %s: expected a single YAML document", path)
	}
	if doc.Kind == yaml.DocumentNode {
		// A null document ("---" or "null") loads as an empty config.
		if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.ScalarNode && doc.Content[0].Tag == "!!null" {
			null := doc.Content[0]
			doc.Content[0] = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", HeadComment: null.HeadComment, FootComment: null.FootComment}
		}
		if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
			return nil, fmt.Errorf("parsing config %s: expected a mapping of keys to values", path)
		}
		file.doc = &doc
		file.hadDocument = true
	}
	return file, nil
}

func (f *configFile) mapping() *yaml.Node {
	if f.doc == nil {
		f.doc = &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	return f.doc.Content[0]
}

// matchesKey reports whether a top-level entry named name holds key,
// including the "env" alias for environment.
func matchesKey(name, key string) bool {
	return name == key || (key == "environment" && name == "env")
}

// set replaces the first entry for key in place, keeping its position and
// comments, and removes any later duplicates; a new key is appended.
func (f *configFile) set(key, value, tag string) {
	m := f.mapping()
	for i := 0; i+1 < len(m.Content); i += 2 {
		if !matchesKey(m.Content[i].Value, key) {
			continue
		}
		m.Content[i].Value = key
		old := m.Content[i+1]
		m.Content[i+1] = &yaml.Node{
			Kind:        yaml.ScalarNode,
			Tag:         tag,
			Value:       value,
			HeadComment: old.HeadComment,
			LineComment: old.LineComment,
			FootComment: old.FootComment,
		}
		f.removeFrom(i+2, key)
		return
	}
	// An empty flow mapping ("{}") would otherwise stay inline.
	if len(m.Content) == 0 {
		m.Style &^= yaml.FlowStyle
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value},
	)
}

// removeFrom deletes the entries for key at or after the given content index
// and reports whether any existed.
func (f *configFile) removeFrom(start int, key string) bool {
	if f.doc == nil {
		return false
	}
	m := f.mapping()
	removed := false
	content := m.Content[:start]
	for i := start; i+1 < len(m.Content); i += 2 {
		if matchesKey(m.Content[i].Value, key) {
			removed = true
			continue
		}
		content = append(content, m.Content[i], m.Content[i+1])
	}
	m.Content = content
	return removed
}

// write encodes the edited file, checks that Load still accepts it, and
// replaces the file atomically so a failed write leaves the original intact.
func (f *configFile) write(path string) error {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(f.doc); err != nil {
		return err
	}
	if err := encoder.Close(); err != nil {
		return err
	}
	data := buf.Bytes()
	if f.commentsOnly() {
		data = append(append(bytes.TrimRight(f.raw, "\n"), '\n'), data...)
	}
	var check Config
	if err := yaml.Unmarshal(data, &check); err != nil {
		return fmt.Errorf("config %s would be invalid: %w", path, err)
	}
	return writeFileAtomic(path, data, f.mode)
}

// commentsOnly reports whether the original file held comments but no YAML
// document, which the decoder discards.
func (f *configFile) commentsOnly() bool {
	return !f.hadDocument && len(bytes.TrimSpace(f.raw)) > 0
}

func writeFileAtomic(path string, data []byte, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	file, err := os.CreateTemp(dir, ".config-*")
	if err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	tempPath := file.Name()
	// A no-op once the rename below succeeds.
	defer os.Remove(tempPath)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	// Flush before the rename so a crash cannot leave an empty config.
	if err := file.Sync(); err != nil {
		file.Close()
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := os.Chmod(tempPath, mode); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	return nil
}
