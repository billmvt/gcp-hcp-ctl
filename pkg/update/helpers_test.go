package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync/atomic"
	"testing"
)

// newFakeGitHub serves the releases/latest endpoint and asset downloads for
// the given assets, and counts API requests. The returned Release points at
// the served asset URLs.
func newFakeGitHub(t *testing.T, tag string, assets map[string][]byte) (*httptest.Server, *Release, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	release := &Release{TagName: tag}
	mux := http.NewServeMux()
	var server *httptest.Server
	mux.HandleFunc("/repos/"+DefaultRepo+"/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"tag_name":%q,"assets":[`, tag)
		for i, asset := range release.Assets {
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `{"name":%q,"browser_download_url":%q}`, asset.Name, server.URL+"/download/"+asset.Name)
		}
		fmt.Fprint(w, "]}")
	})
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		content := assets[name]
		mux.HandleFunc("/download/"+name, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(content)
		})
		release.Assets = append(release.Assets, Asset{Name: name})
	}
	server = httptest.NewServer(mux)
	t.Cleanup(server.Close)
	for i := range release.Assets {
		release.Assets[i].BrowserDownloadURL = server.URL + "/download/" + release.Assets[i].Name
	}
	return server, release, &requests
}

// currentAssetName returns the release archive name for the host platform.
func currentAssetName(t *testing.T) string {
	t.Helper()
	name, err := AssetName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatalf("host platform %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	return name
}

// releaseAssets builds the archive and checksums assets for a release whose
// archive contains the given binary content. The archive format follows the
// host platform's release asset, so the suite also works on Windows.
func releaseAssets(t *testing.T, binary []byte) map[string][]byte {
	t.Helper()
	name := currentAssetName(t)
	var archive []byte
	if runtime.GOOS == "windows" {
		archive = zipBytes(t, binaryName("windows"), binary)
	} else {
		archive = tarGzBytes(t, binaryName(runtime.GOOS), binary)
	}
	return map[string][]byte{
		name:                         archive,
		ChecksumsAssetName("v0.2.0"): []byte(fmt.Sprintf("%s  %s\n", sha256Hex(archive), name)),
	}
}

func tarGzBytes(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipBytes(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entry, err := zw.Create(name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := entry.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fakeExecutable writes a stand-in binary and points the package's executable
// resolution at it for the duration of the test.
func fakeExecutable(t *testing.T, content string) string {
	t.Helper()
	orig := osExecutable
	exe := filepath.Join(t.TempDir(), "osd")
	if err := os.WriteFile(exe, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	osExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { osExecutable = orig })
	return exe
}

// markReleaseBuild stamps the test binary as a release-pipeline build, the
// way hack/release-build.sh injects the flag at build time.
func markReleaseBuild(t *testing.T) {
	t.Helper()
	orig := ReleaseBuild
	ReleaseBuild = "true"
	t.Cleanup(func() { ReleaseBuild = orig })
}
