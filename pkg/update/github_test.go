package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLatestRelease(t *testing.T) {
	var gotPath, gotAccept, gotAuth, gotAPITestVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAccept, gotAuth = r.URL.Path, r.Header.Get("Accept"), r.Header.Get("Authorization")
		gotAPITestVersion = r.Header.Get("X-GitHub-Api-Version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","assets":[` +
			`{"name":"osd_darwin_arm64.tar.gz","browser_download_url":"https://example.com/osd_darwin_arm64.tar.gz"},` +
			`{"name":"osd_v0.2.0_SHA256SUMS","browser_download_url":"https://example.com/osd_v0.2.0_SHA256SUMS"}]}`))
	}))
	defer server.Close()

	client := NewClient(WithBaseURL(server.URL), WithToken("test-token"))
	release, err := client.LatestRelease(context.Background())
	if err != nil {
		t.Fatalf("LatestRelease: %v", err)
	}
	if release.TagName != "v0.2.0" {
		t.Errorf("tag = %q, want v0.2.0", release.TagName)
	}
	if len(release.Assets) != 2 || release.Assets[0].Name != "osd_darwin_arm64.tar.gz" {
		t.Errorf("assets = %+v", release.Assets)
	}
	if release.Assets[1].BrowserDownloadURL != "https://example.com/osd_v0.2.0_SHA256SUMS" {
		t.Errorf("asset URL = %q", release.Assets[1].BrowserDownloadURL)
	}
	if want := "/repos/" + DefaultRepo + "/releases/latest"; gotPath != want {
		t.Errorf("request path = %q, want %q", gotPath, want)
	}
	if gotAccept != "application/vnd.github+json" {
		t.Errorf("Accept = %q", gotAccept)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotAPITestVersion != "2022-11-28" {
		t.Errorf("X-GitHub-Api-Version = %q", gotAPITestVersion)
	}
}

func TestLatestReleaseErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{name: "not found", status: http.StatusNotFound, body: `{"message":"Not Found"}`, wantErr: "GitHub API returned 404"},
		{name: "rate limited", status: http.StatusForbidden, body: `{"message":"rate limit"}`, wantErr: "GitHub API returned 403"},
		{name: "invalid json", status: http.StatusOK, body: `{`, wantErr: "parsing GitHub release"},
		{name: "missing tag", status: http.StatusOK, body: `{"assets":[]}`, wantErr: "no tag name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			client := NewClient(WithBaseURL(server.URL))
			_, err := client.LatestRelease(context.Background())
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestLatestReleaseHonorsContextDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Second)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	client := NewClient(WithBaseURL(server.URL))
	if _, err := client.LatestRelease(ctx); err == nil {
		t.Fatal("expected a deadline error")
	}
}

func TestDownload(t *testing.T) {
	content := []byte("release-archive-bytes")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(content)
	}))
	defer server.Close()

	client := NewClient(WithBaseURL(server.URL))
	dest := filepath.Join(t.TempDir(), "archive.tar.gz")
	if err := client.Download(context.Background(), server.URL+"/download/archive.tar.gz", dest); err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(content) {
		t.Errorf("downloaded %q, want %q", got, content)
	}
}

func TestDownloadError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.NotFound(w, nil)
	}))
	defer server.Close()
	client := NewClient(WithBaseURL(server.URL))
	dest := filepath.Join(t.TempDir(), "archive.tar.gz")
	err := client.Download(context.Background(), server.URL+"/download/archive.tar.gz", dest)
	if err == nil || !strings.Contains(err.Error(), "archive.tar.gz") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("error = %v, want a 404 download error naming the asset", err)
	}
	if _, statErr := os.Stat(dest); statErr == nil {
		t.Error("failed download left a file behind")
	}
}
