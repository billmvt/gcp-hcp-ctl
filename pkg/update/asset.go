package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// AssetName returns the release archive name hack/release-build.sh publishes
// for the given platform: osd_<os>_<arch>.tar.gz (zip on Windows), where
// <os> is the Go GOOS value.
func AssetName(goos, goarch string) (string, error) {
	var osName string
	switch goos {
	case "linux":
		osName = "linux"
	case "darwin":
		osName = "darwin"
	case "windows":
		osName = "windows"
	default:
		return "", fmt.Errorf("unsupported operating system %q", goos)
	}
	switch goarch {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("unsupported architecture %q", goarch)
	}
	extension := "tar.gz"
	if goos == "windows" {
		extension = "zip"
	}
	return fmt.Sprintf("osd_%s_%s.%s", osName, goarch, extension), nil
}

// ChecksumsAssetName returns the release's checksum file name.
func ChecksumsAssetName(tag string) string {
	return fmt.Sprintf("osd_%s_SHA256SUMS", tag)
}

func binaryName(goos string) string {
	if goos == "windows" {
		return "osd.exe"
	}
	return "osd"
}

// ExtractBinary reads the osd executable from a release archive. The
// archives published by hack/release-build.sh contain exactly one file; the
// base-name match also rejects any unexpected directory components.
func ExtractBinary(archivePath, goos string) ([]byte, error) {
	name := binaryName(goos)
	if strings.HasSuffix(archivePath, ".zip") {
		return extractFromZip(archivePath, name)
	}
	return extractFromTarGz(archivePath, name)
}

func extractFromTarGz(archivePath, name string) ([]byte, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Base(archivePath), err)
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", filepath.Base(archivePath), err)
		}
		if header.Typeflag != tar.TypeReg || filepath.Clean(header.Name) != name {
			continue
		}
		return io.ReadAll(reader)
	}
	return nil, fmt.Errorf("%s does not contain %s", filepath.Base(archivePath), name)
}

func extractFromZip(archivePath, name string) ([]byte, error) {
	reader, err := zip.OpenReader(archivePath)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	for _, file := range reader.File {
		if file.FileInfo().IsDir() || filepath.Clean(file.Name) != name {
			continue
		}
		return readZipEntry(file)
	}
	return nil, fmt.Errorf("%s does not contain %s", filepath.Base(archivePath), name)
}

func readZipEntry(file *zip.File) ([]byte, error) {
	content, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer content.Close()
	return io.ReadAll(content)
}
