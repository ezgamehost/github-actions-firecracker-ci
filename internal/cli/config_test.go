package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/cli"
)

func TestOfflineConfigAndStartup(t *testing.T) {
	example, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Chdir(dir)
	// All secret paths point to missing files. Checking must stay offline.
	contents := bytes.ReplaceAll(
		example,
		[]byte("/run/secrets/"),
		[]byte(filepath.ToSlash(dir)+"/"),
	)
	if err = os.WriteFile("config.yaml", contents, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--check"}, {"--config", "config.yaml", "--check"}} {
		var out, diagnostics bytes.Buffer
		status := cli.Run(args, &out, &diagnostics)
		if status != 0 || !strings.Contains(out.String(), "3 pools, 12 host slots") ||
			diagnostics.Len() != 0 {
			t.Errorf(
				"checking %v returned %d, output=%q, errors=%q",
				args,
				status,
				out.String(),
				diagnostics.String(),
			)
		}
	}
	for _, args := range [][]string{
		{"--run"},
		{"--config", "config.yaml"},
		{"--config", "missing", "--check"},
	} {
		var out, diagnostics bytes.Buffer
		if status := cli.Run(
			args,
			&out,
			&diagnostics,
		); status != 1 || out.Len() != 0 ||
			diagnostics.Len() == 0 {
			t.Errorf(
				"missing runtime files for %v returned %d, output=%q, errors=%q",
				args,
				status,
				out.String(),
				diagnostics.String(),
			)
		}
	}
}

func TestAmbiguousModesNeverStartController(t *testing.T) {
	for _, args := range [][]string{
		{"--check", "--run"}, {"--version", "--config", "none"}, {"--run=false"},
		{"--check=false"}, {"--version=false"}, {"--check=false", "--config", "none"},
	} {
		var out, diagnostics bytes.Buffer
		if status := cli.Run(
			args,
			&out,
			&diagnostics,
		); status != 2 ||
			!strings.Contains(diagnostics.String(), "choose one") {
			t.Errorf(
				"unexpected mode handling for %v: status=%d, stderr=%q",
				args,
				status,
				diagnostics.String(),
			)
		}
	}
}
