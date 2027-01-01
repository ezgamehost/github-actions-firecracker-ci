// Command firecracker-guest supervises one JIT runner inside a microVM.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
)

func main() {
	var err error
	if filepath.Base(os.Args[0]) == "Runner.Worker" {
		err = guest.Worker(os.Args)
	} else {
		err = guest.Run()
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
