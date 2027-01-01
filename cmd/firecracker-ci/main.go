// Command firecracker-ci is the entry point for GitHub Actions Firecracker CI.
package main

import (
	"os"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))
}
