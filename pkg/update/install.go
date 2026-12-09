package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// osExecutable is swapped in tests so Install can target a temporary binary.
var osExecutable = os.Executable

// InstallOptions controls an in-place self-update.
type InstallOptions struct {
	// Client fetches release assets.
	Client *Client
	// GOOS and GOARCH select the release archive; each defaults to the
	// runtime value.
	GOOS, GOARCH string
	// Executable is the binary to replace; it defaults to the running
	// executable with symlinks resolved.
	Executable string
	// Stdout receives progress output; it defaults to io.Discard.
	Stdout io.Writer
}

// InstallResult reports a completed self-update.
type InstallResult struct {
	ToVersion  string
	AssetName  string
	Executable string
}

// writef writes formatted output, surfacing writer failures instead of
// reporting success without delivering the message.
func writef(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format, args...)
	return err
}

// Install downloads the release's archive and checksums for the target
// platform, verifies the archive checksum, and replaces the executable in
// place. The replacement is a rename, so a running process keeps its old
// inode and the update takes effect on the next invocation.
func Install(ctx context.Context, release *Release, opts *InstallOptions) (*InstallResult, error) {
	goos, goarch := opts.GOOS, opts.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = io.Discard
	}

	assetName, err := AssetName(goos, goarch)
	if err != nil {
		return nil, err
	}
	archive := findAsset(release, assetName)
	if archive == nil {
		return nil, fmt.Errorf("release %s has no %s asset", release.TagName, assetName)
	}
	checksums := findAsset(release, ChecksumsAssetName(release.TagName))
	if checksums == nil {
		return nil, fmt.Errorf("release %s has no %s asset", release.TagName, ChecksumsAssetName(release.TagName))
	}
	exe := opts.Executable
	if exe == "" {
		exe, err = currentExecutable()
		if err != nil {
			return nil, err
		}
	}

	workDir, err := os.MkdirTemp("", "osd-update-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)

	if err := writef(stdout, "Downloading %s...\n", assetName); err != nil {
		return nil, err
	}
	archivePath := filepath.Join(workDir, assetName)
	if err := opts.Client.Download(ctx, archive.BrowserDownloadURL, archivePath); err != nil {
		return nil, err
	}
	sumsPath := filepath.Join(workDir, "SHA256SUMS")
	if err := opts.Client.Download(ctx, checksums.BrowserDownloadURL, sumsPath); err != nil {
		return nil, err
	}
	if err := verifyChecksum(archivePath, sumsPath, assetName); err != nil {
		return nil, err
	}
	if err := writef(stdout, "Checksum verified.\n"); err != nil {
		return nil, err
	}
	binary, err := ExtractBinary(archivePath, goos)
	if err != nil {
		return nil, err
	}
	if err := writef(stdout, "Updating %s...\n", exe); err != nil {
		return nil, err
	}
	if err := replaceExecutable(exe, binary); err != nil {
		return nil, err
	}
	return &InstallResult{
		ToVersion:  release.TagName,
		AssetName:  assetName,
		Executable: exe,
	}, nil
}

func findAsset(release *Release, name string) *Asset {
	for i := range release.Assets {
		if release.Assets[i].Name == name {
			return &release.Assets[i]
		}
	}
	return nil
}

// currentExecutable returns the running executable with symlinks resolved so
// the update replaces the real file, not a symlink to it.
func currentExecutable() (string, error) {
	exe, err := osExecutable()
	if err != nil {
		return "", fmt.Errorf("locating the osd executable: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return exe, nil
}

// verifyChecksum checks the downloaded archive against the release's
// SHA256SUMS entry, guarding against corrupted or truncated downloads.
func verifyChecksum(archivePath, sumsPath, assetName string) error {
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return fmt.Errorf("reading checksums: %w", err)
	}
	want, ok := checksumFor(string(sums), assetName)
	if !ok {
		return fmt.Errorf("checksums file does not list %s", assetName)
	}
	content, err := os.ReadFile(archivePath)
	if err != nil {
		return err
	}
	got := sha256.Sum256(content)
	gotHex := hex.EncodeToString(got[:])
	if !strings.EqualFold(gotHex, want) {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", assetName, want, gotHex)
	}
	return nil
}

// checksumFor finds an asset's SHA-256 in sha256sum output. It tolerates the
// binary-mode "*" marker some checksum tools emit.
func checksumFor(sums, assetName string) (string, bool) {
	for _, line := range strings.Split(sums, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") == assetName {
			return fields[0], true
		}
	}
	return "", false
}

// updateLockStaleAfter is how old a lock file may be before a concurrent
// osd update considers it abandoned (for example after a crash) and
// breaks it.
const updateLockStaleAfter = 10 * time.Minute

// acquireUpdateLock takes an exclusive lock file beside the executable,
// serializing the Windows backup-and-replace sequence. Unix renames are
// atomic and staging files are unique per update, so only the Windows
// rotation through the ".old" backup needs the guard: it briefly leaves the
// executable absent, and concurrent updates could otherwise delete or
// rotate each other's backup. A lock older than updateLockStaleAfter is
// treated as abandoned and broken once.
func acquireUpdateLock(exe string) (*os.File, error) {
	lockPath := exe + ".lock"
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_TRUNC, 0o666)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, statErr := os.Stat(lockPath)
		if statErr != nil || time.Since(info.ModTime()) < updateLockStaleAfter {
			return nil, fmt.Errorf("another osd update appears to be in progress; wait for it to finish or remove %s", lockPath)
		}
		os.Remove(lockPath) // abandoned lock from a crashed updater
	}
}

// replaceExecutable writes the new binary beside the current executable and
// renames it into place. On Windows a running executable cannot be renamed
// over, so the old one is rotated to a ".old" file first and restored if the
// swap fails; the rotation is serialized by a lock file so concurrent
// updates cannot interfere with each other's backup.
func replaceExecutable(exe string, binary []byte) error {
	info, err := os.Stat(exe)
	if err != nil {
		return fmt.Errorf("locating %s: %w", exe, err)
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o755
	}
	dir := filepath.Dir(exe)
	// Stage the new binary in a uniquely named sibling file. The exclusive
	// create keeps concurrent updates from truncating each other's staging
	// file, and staying on the executable's filesystem keeps the final
	// rename atomic.
	file, err := os.CreateTemp(dir, ".osd.update-*")
	if err != nil {
		return unwritable(dir, err)
	}
	newPath := file.Name()
	// CreateTemp creates the file 0600; apply the executable's own mode
	// before the rename so the replaced binary never exists without it.
	if err := file.Chmod(mode); err != nil {
		file.Close()
		os.Remove(newPath)
		return fmt.Errorf("setting the staged binary's mode: %w", err)
	}
	if _, err := file.Write(binary); err != nil {
		file.Close()
		os.Remove(newPath)
		return fmt.Errorf("writing the updated binary: %w", err)
	}
	if err := file.Close(); err != nil {
		os.Remove(newPath)
		return fmt.Errorf("writing the updated binary: %w", err)
	}

	if runtime.GOOS == "windows" {
		lock, err := acquireUpdateLock(exe)
		if err != nil {
			os.Remove(newPath)
			return fmt.Errorf("cannot update %s: %w", exe, err)
		}
		defer os.Remove(lock.Name())
		defer lock.Close()

		backup := exe + ".old"
		os.Remove(backup)
		if err := os.Rename(exe, backup); err != nil {
			os.Remove(newPath)
			return unwritable(dir, err)
		}
		if err := os.Rename(newPath, exe); err != nil {
			os.Remove(newPath)
			if restoreErr := os.Rename(backup, exe); restoreErr != nil {
				return fmt.Errorf("installing the updated binary: %w; restoring the previous binary also failed (%v); the previous binary is preserved at %s", err, restoreErr, backup)
			}
			return err
		}
		return nil
	}
	if err := os.Rename(newPath, exe); err != nil {
		os.Remove(newPath)
		return err
	}
	return nil
}

func unwritable(dir string, err error) error {
	return fmt.Errorf("cannot update the binary in %s: %w (if osd was installed by a package manager, update it that way or download from https://github.com/%s/releases)", dir, err, DefaultRepo)
}
