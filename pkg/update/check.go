package update

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/openshift-online/gcp-hcp-ctl/pkg/config"
)

// DefaultCheckInterval is how often the outdated warning refreshes the latest
// known release from GitHub.
const DefaultCheckInterval = 24 * time.Hour

// checkState is the cache persisted between checks.
type checkState struct {
	LastChecked   time.Time `json:"last_checked"`
	LatestVersion string    `json:"latest_version,omitempty"`
}

// Checker performs the cached outdated-version check behind the CLI's update
// warning. It is best-effort: every failure is silent so the check can never
// break a command or pollute its output.
type Checker struct {
	client         *Client
	currentVersion string
	cachePath      string
	interval       time.Duration
	now            func() time.Time
}

// CheckerOption customizes a Checker.
type CheckerOption func(*Checker)

// WithCachePath overrides where the check state is persisted.
func WithCachePath(path string) CheckerOption {
	return func(c *Checker) {
		if path != "" {
			c.cachePath = path
		}
	}
}

// WithCheckClient overrides the GitHub client used for the check.
func WithCheckClient(client *Client) CheckerOption {
	return func(c *Checker) {
		if client != nil {
			c.client = client
		}
	}
}

// WithCheckInterval overrides the refresh interval.
func WithCheckInterval(interval time.Duration) CheckerOption {
	return func(c *Checker) {
		if interval > 0 {
			c.interval = interval
		}
	}
}

// WithNow overrides the clock.
func WithNow(now func() time.Time) CheckerOption {
	return func(c *Checker) {
		if now != nil {
			c.now = now
		}
	}
}

// NewChecker returns a Checker for the given current version with production
// defaults: the state is cached under the CLI's config directory (~/.osd,
// falling back to a legacy ~/.gcphcpctl) and refreshed at most once
// per 24 hours.
func NewChecker(currentVersion string, opts ...CheckerOption) *Checker {
	checker := &Checker{
		client:         NewClient(),
		currentVersion: currentVersion,
		cachePath:      DefaultCachePath(),
		interval:       DefaultCheckInterval,
		now:            time.Now,
	}
	for _, opt := range opts {
		opt(checker)
	}
	return checker
}

// DefaultCachePath returns the state file path under the CLI's config
// directory.
func DefaultCachePath() string {
	dir := config.DefaultConfigDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "update-check.json")
}

// WarnIfOutdated writes a warning to w when a newer release exists. The
// GitHub request runs at most once per interval, recorded in the cache file,
// so a persistent failure (for example while offline) also backs off instead
// of delaying every command. The limit is best-effort under concurrency:
// simultaneous invocations that all see a stale cache can each fetch once
// before any of them records the backoff. Development builds and any check
// failure are silent.
func (c *Checker) WarnIfOutdated(ctx context.Context, w io.Writer) {
	if !IsReleaseBuild(c.currentVersion) {
		return
	}
	// A missing or corrupt cache is recoverable: it reads as zero state and
	// forces the refresh below.
	state, _ := readCheckState(c.cachePath)
	if c.now().Sub(state.LastChecked) < c.interval {
		// The latest version from a previous check stays usable while the
		// cache is fresh, even when the refresh that produced it failed.
		c.warn(w, state.LatestVersion)
		return
	}
	// Record the backoff before the request. When the state cannot be
	// persisted (for example a read-only cache directory), skipping the
	// check entirely is better than delaying every command on a network
	// round trip whose outcome can never be remembered.
	state.LastChecked = c.now()
	if err := writeCheckState(c.cachePath, state); err != nil {
		return
	}
	if release, err := c.client.LatestRelease(ctx); err == nil {
		if _, ok := ParseVersion(release.TagName); ok {
			state.LatestVersion = release.TagName
			// Best effort: the backoff is already durable, so a failure to
			// record the new latest only costs a later refresh.
			_ = writeCheckState(c.cachePath, state)
		}
	}
	c.warn(w, state.LatestVersion)
}

// warn prints the outdated warning when latest is a newer release version.
func (c *Checker) warn(w io.Writer, latest string) {
	current, ok := ParseVersion(c.currentVersion)
	if !ok {
		return
	}
	latestVersion, ok := ParseVersion(latest)
	if !ok {
		return
	}
	if current.Compare(latestVersion) >= 0 {
		return
	}
	fmt.Fprintf(w, "warning: osd %s is outdated (latest: %s). Run 'osd update' to upgrade.\n", c.currentVersion, latest)
}

func readCheckState(path string) (checkState, error) {
	var state checkState
	if path == "" {
		return state, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return checkState{}, err
	}
	return state, nil
}

// writeCheckState atomically replaces the cache: a concurrent reader sees
// either the previous state or the complete new one, never a truncated or
// partially written file, and a failed write leaves the previous state in
// place.
func writeCheckState(path string, state checkState) error {
	if path == "" {
		return fmt.Errorf("no cache path is available")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".update-check-*")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	// A no-op once the rename below succeeds.
	defer os.Remove(tempPath)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tempPath, 0o600); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
