package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMain(tests *testing.M) {
	if filepath.Base(os.Args[0]) == "firecracker-ci" {
		main()
	}
	os.Exit(tests.Run())
}

// Exercise the real process exit code and diagnostics when an operator
// accidentally pastes a token into YAML instead of referencing a file.
func TestProcessRejectsInlineTokenWithoutPrintingIt(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	secret := []byte("sensitive-test-input")
	contents = bytes.Replace(contents, []byte("/run/secrets/test-pat"), secret, 1)
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, "config.yaml"), contents, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "--check")
	cmd.Args[0] = "firecracker-ci"
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	var failed *exec.ExitError
	if !errors.As(err, &failed) || failed.ExitCode() != 1 {
		t.Fatalf("expected configuration error, got %v", err)
	}
	if len(output) == 0 || bytes.Contains(output, secret) {
		t.Fatal("missing or unsafe diagnostic")
	}
}
