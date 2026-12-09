package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMainExitsNonzeroOnCommandFailure checks that main() surfaces a failing
// command's error to stderr exactly once (no cobra usage dump) and exits
// non-zero. It uses the natural missing-region failure: `cluster list` resolves
// to the default environment but has no region and no explicit endpoint, so it
// fails in pre-run, before any network call or credential lookup, which keeps
// the test hermetic and deterministic.
func TestMainExitsNonzeroOnCommandFailure(t *testing.T) {
	if os.Getenv("OSD_MAIN_TEST_CHILD") == "1" {
		os.Args = []string{"osd", "--config", os.Getenv("OSD_MAIN_TEST_CONFIG"), "cluster", "list"}
		main()
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainExitsNonzeroOnCommandFailure$")
	tmp := t.TempDir()
	// Give the child a minimal, hermetic environment rather than inheriting the
	// shell's: no OSD_* or GCPHCPCTL_* can leak in to supply an endpoint or
	// environment, so the child has neither. config/HOME point at an empty
	// temp dir.
	cmd.Env = []string{
		"OSD_MAIN_TEST_CHILD=1",
		"OSD_MAIN_TEST_CONFIG=" + filepath.Join(tmp, "missing-config.yaml"),
		"HOME=" + tmp,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()

	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, stdout = %q, stderr = %q", err, stdout.String(), stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	// The command error is surfaced to stderr once, with no usage dump
	// (SilenceUsage/SilenceErrors), no successful-list output, and no reference
	// to the hidden targeting flags.
	got := stderr.String()
	if strings.Count(got, "no platform API endpoint available") != 1 || strings.Contains(got, "Usage:") || strings.Contains(got, "No clusters found") || strings.Contains(got, "--env") || strings.Contains(got, "--api-endpoint") {
		t.Fatalf("unexpected command diagnostic: %q", got)
	}
}
