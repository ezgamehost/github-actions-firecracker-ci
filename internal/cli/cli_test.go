package cli_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/cli"
)

func TestUsage(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		status int
		stderr string
	}{
		{name: "no arguments", stderr: "Usage of firecracker-ci"},
		{name: "help", args: []string{"--help"}, stderr: "Usage of firecracker-ci"},
		{name: "unknown flag", args: []string{"--unknown"}, status: 2, stderr: "unknown"},
		{name: "extra argument", args: []string{"extra"}, status: 2, stderr: "unexpected argument"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			status := cli.Run(test.args, &stdout, &stderr)
			if status != test.status {
				t.Errorf("exit status = %d, want %d", status, test.status)
			}
			if stdout.Len() != 0 {
				t.Errorf("unexpected stdout %q", stdout.String())
			}
			if !strings.Contains(stderr.String(), test.stderr) {
				t.Errorf("stderr = %q, want text containing %q", stderr.String(), test.stderr)
			}
		})
	}
}

func TestVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	status := cli.Run([]string{"--version"}, &stdout, &stderr)
	if status != 0 || stderr.Len() != 0 {
		t.Fatalf("exit status = %d, stderr = %q", status, stderr.String())
	}

	fields := strings.Fields(stdout.String())
	if len(fields) != 2 || fields[0] != "firecracker-ci" {
		t.Errorf("expected command name and version, got %q", stdout.String())
	}
}
