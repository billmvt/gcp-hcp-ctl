package update

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAssetName(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch string
		want         string
		wantErr      string
	}{
		{goos: "linux", goarch: "amd64", want: "osd_linux_amd64.tar.gz"},
		{goos: "linux", goarch: "arm64", want: "osd_linux_arm64.tar.gz"},
		{goos: "darwin", goarch: "amd64", want: "osd_darwin_amd64.tar.gz"},
		{goos: "darwin", goarch: "arm64", want: "osd_darwin_arm64.tar.gz"},
		{goos: "windows", goarch: "amd64", want: "osd_windows_amd64.zip"},
		{goos: "windows", goarch: "arm64", want: "osd_windows_arm64.zip"},
		{goos: "plan9", goarch: "amd64", wantErr: `unsupported operating system "plan9"`},
		{goos: "linux", goarch: "386", wantErr: `unsupported architecture "386"`},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			got, err := AssetName(tc.goos, tc.goarch)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("AssetName = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChecksumsAssetName(t *testing.T) {
	if got := ChecksumsAssetName("v0.2.0"); got != "osd_v0.2.0_SHA256SUMS" {
		t.Errorf("ChecksumsAssetName = %q", got)
	}
}

func TestExtractBinary(t *testing.T) {
	content := []byte("#!/bin/sh\necho osd\n")
	dir := t.TempDir()

	tarPath := filepath.Join(dir, "osd_darwin_arm64.tar.gz")
	if err := os.WriteFile(tarPath, tarGzBytes(t, "osd", content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ExtractBinary(tarPath, "darwin")
	if err != nil {
		t.Fatalf("ExtractBinary tar.gz: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("tar.gz extracted %q, want %q", got, content)
	}

	zipPath := filepath.Join(dir, "osd_windows_amd64.zip")
	if err := os.WriteFile(zipPath, zipBytes(t, "osd.exe", content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = ExtractBinary(zipPath, "windows")
	if err != nil {
		t.Fatalf("ExtractBinary zip: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("zip extracted %q, want %q", got, content)
	}
}

func TestExtractBinaryMissingEntry(t *testing.T) {
	dir := t.TempDir()
	tarPath := filepath.Join(dir, "osd_linux_amd64.tar.gz")
	if err := os.WriteFile(tarPath, tarGzBytes(t, "readme.txt", []byte("not the binary")), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ExtractBinary(tarPath, "linux")
	if err == nil || !strings.Contains(err.Error(), "does not contain osd") {
		t.Fatalf("error = %v, want a missing-entry error", err)
	}
}

func TestChecksumFor(t *testing.T) {
	sums := "1111111111111111111111111111111111111111111111111111111111111111  osd_linux_amd64.tar.gz\n" +
		"2222222222222222222222222222222222222222222222222222222222222222 *osd_darwin_arm64.tar.gz\n"
	if got, ok := checksumFor(sums, "osd_linux_amd64.tar.gz"); !ok || got != "1111111111111111111111111111111111111111111111111111111111111111" {
		t.Errorf("checksumFor(plain) = %q, %t", got, ok)
	}
	// The binary-mode "*" marker some checksum tools emit is tolerated.
	if got, ok := checksumFor(sums, "osd_darwin_arm64.tar.gz"); !ok || !strings.HasPrefix(got, "2222") {
		t.Errorf("checksumFor(starred) = %q, %t", got, ok)
	}
	if _, ok := checksumFor(sums, "osd_windows_amd64.zip"); ok {
		t.Error("checksumFor returned a value for an unlisted asset")
	}
}
