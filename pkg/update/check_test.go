package update

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWarnIfOutdatedFetchesAndCaches(t *testing.T) {
	markReleaseBuild(t)
	server, _, requests := newFakeGitHub(t, "v0.2.0", nil)
	cache := filepath.Join(t.TempDir(), "update-check.json")
	checker := NewChecker("v0.1.0",
		WithCachePath(cache),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))

	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if got := requests.Load(); got != 1 {
		t.Fatalf("API requests = %d, want 1", got)
	}
	if !strings.Contains(warnings.String(), "osd v0.1.0 is outdated (latest: v0.2.0)") {
		t.Errorf("missing outdated warning:\n%s", warnings.String())
	}
	if !strings.Contains(warnings.String(), "osd update") {
		t.Errorf("warning does not suggest the update command:\n%s", warnings.String())
	}

	data, err := os.ReadFile(cache)
	if err != nil {
		t.Fatalf("cache file not written: %v", err)
	}
	var state struct {
		LatestVersion string `json:"latest_version"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("parsing cache file: %v", err)
	}
	if state.LatestVersion != "v0.2.0" {
		t.Errorf("cached latest = %q, want v0.2.0", state.LatestVersion)
	}
	// The atomic replacement must not leave staging files behind.
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(cache), ".update-check-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("cache staging files left behind: %v", leftovers)
	}

	// A second check within the interval uses the cache: no new request, and
	// the warning is still shown.
	warnings.Reset()
	checker.WarnIfOutdated(context.Background(), &warnings)
	if got := requests.Load(); got != 1 {
		t.Errorf("API requests = %d, want the cache to prevent a refetch", got)
	}
	if !strings.Contains(warnings.String(), "v0.1.0 is outdated") {
		t.Errorf("cached check lost the warning:\n%s", warnings.String())
	}
}

func TestWarnIfOutdatedSilentWhenCurrent(t *testing.T) {
	markReleaseBuild(t)
	server, _, requests := newFakeGitHub(t, "v0.2.0", nil)
	checker := NewChecker("v0.2.0",
		WithCachePath(filepath.Join(t.TempDir(), "update-check.json")),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))

	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if warnings.Len() != 0 {
		t.Errorf("up-to-date version produced output:\n%s", warnings.String())
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("API requests = %d, want 1", got)
	}
}

func TestWarnIfOutdatedSkipsDevelopmentBuilds(t *testing.T) {
	for _, version := range []string{"dev", "unknown", "abc1234", "v0.2.0-14-gabc1234", "v0.2.0-dirty"} {
		t.Run(version, func(t *testing.T) {
			server, _, requests := newFakeGitHub(t, "v9.0.0", nil)
			checker := NewChecker(version,
				WithCachePath(filepath.Join(t.TempDir(), "update-check.json")),
				WithCheckClient(NewClient(WithBaseURL(server.URL))))
			var warnings bytes.Buffer
			checker.WarnIfOutdated(context.Background(), &warnings)
			if warnings.Len() != 0 {
				t.Errorf("development build produced output:\n%s", warnings.String())
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("development build made %d API requests", got)
			}
		})
	}
}

func TestWarnIfOutdatedSilentOnFailureAndBacksOff(t *testing.T) {
	markReleaseBuild(t)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	cache := filepath.Join(t.TempDir(), "update-check.json")
	checker := NewChecker("v0.1.0",
		WithCachePath(cache),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))

	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if warnings.Len() != 0 {
		t.Errorf("failed check produced output:\n%s", warnings.String())
	}
	if requests != 1 {
		t.Fatalf("API requests = %d, want 1", requests)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("failed check did not record its backoff: %v", err)
	}

	// The backoff prevents a second attempt (and a second delay) within the
	// interval even though no latest version was learned.
	warnings.Reset()
	checker.WarnIfOutdated(context.Background(), &warnings)
	if requests != 1 {
		t.Errorf("API requests = %d, want the backoff to prevent a refetch", requests)
	}
	if warnings.Len() != 0 {
		t.Errorf("backed-off check produced output:\n%s", warnings.String())
	}
}

func TestWarnIfOutdatedUsesStaleCacheWhenOffline(t *testing.T) {
	markReleaseBuild(t)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	cache := filepath.Join(t.TempDir(), "update-check.json")
	stale := time.Now().Add(-48 * time.Hour)
	data, err := json.Marshal(checkState{LastChecked: stale, LatestVersion: "v0.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache, data, 0o600); err != nil {
		t.Fatal(err)
	}

	checker := NewChecker("v0.1.0",
		WithCachePath(cache),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))
	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if requests != 1 {
		t.Fatalf("API requests = %d, want 1 refresh attempt", requests)
	}
	if !strings.Contains(warnings.String(), "latest: v0.2.0") {
		t.Errorf("stale cached version was not used while offline:\n%s", warnings.String())
	}
}

// TestWarnIfOutdatedSkipsWhenBackoffCannotPersist covers a read-only cache
// directory: without a durable backoff the check must skip the network
// entirely rather than delay every command.
func TestWarnIfOutdatedSkipsWhenBackoffCannotPersist(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not enforce directory mode bits for file creation")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	markReleaseBuild(t)
	server, _, requests := newFakeGitHub(t, "v0.2.0", nil)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	checker := NewChecker("v0.1.0",
		WithCachePath(filepath.Join(dir, "update-check.json")),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))
	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if warnings.Len() != 0 {
		t.Errorf("unpersistable backoff produced output:\n%s", warnings.String())
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("API requests = %d, want the check skipped entirely", got)
	}
}

func TestWarnIfOutdatedInvalidCacheRefetches(t *testing.T) {
	markReleaseBuild(t)
	server, _, requests := newFakeGitHub(t, "v0.2.0", nil)
	cache := filepath.Join(t.TempDir(), "update-check.json")
	if err := os.WriteFile(cache, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	checker := NewChecker("v0.1.0",
		WithCachePath(cache),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))
	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if got := requests.Load(); got != 1 {
		t.Fatalf("API requests = %d, want the invalid cache to force a refetch", got)
	}
	if !strings.Contains(warnings.String(), "v0.2.0") {
		t.Errorf("missing warning after refetch:\n%s", warnings.String())
	}
}

// A local build at a clean tag has a release-shaped version but no
// release-pipeline stamp; it must neither warn nor hit the API.
func TestWarnIfOutdatedSkipsUnstampedBuilds(t *testing.T) {
	server, _, requests := newFakeGitHub(t, "v9.9.9", nil)
	checker := NewChecker("v0.1.0",
		WithCachePath(filepath.Join(t.TempDir(), "update-check.json")),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))
	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if warnings.Len() != 0 {
		t.Errorf("unstamped build produced output:\n%s", warnings.String())
	}
	if got := requests.Load(); got != 0 {
		t.Errorf("unstamped build made %d API requests", got)
	}
}

func TestWarnIfOutdatedPrereleaseLatest(t *testing.T) {
	markReleaseBuild(t)
	// GitHub's latest endpoint excludes prereleases, but a prerelease tag in
	// the position must not warn users of an equal-or-older current release.
	server, _, _ := newFakeGitHub(t, "v0.2.0-rc.1", nil)
	checker := NewChecker("v0.2.0",
		WithCachePath(filepath.Join(t.TempDir(), "update-check.json")),
		WithCheckClient(NewClient(WithBaseURL(server.URL))))
	var warnings bytes.Buffer
	checker.WarnIfOutdated(context.Background(), &warnings)
	if warnings.Len() != 0 {
		t.Errorf("an rc latest warned a final current version:\n%s", warnings.String())
	}
}
