package service_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
)

// The driver invokes this binary in place of Firecracker. Emulate only the
// hypervisor's socket handshake and the two Actions executables. Everything
// between the HTTPS endpoint and the guest's worker gate runs unmodified.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "Runner.Worker" {
		if err := guest.Worker(os.Args); err != nil {
			os.Exit(1)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "--no-api" {
		if err := runGuest(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type vsock struct{ net.Listener }

func (l vsock) Accept() (guest.Connection, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		greeting, err := bufio.NewReader(conn).ReadString('\n')
		if err == nil && greeting == fmt.Sprintf("CONNECT %d\n", guest.Port) {
			if _, err = io.WriteString(conn, "OK 7889\n"); err == nil {
				return conn, nil
			}
		}
		_ = conn.Close()
	}
}

func runGuest() error {
	data, err := os.ReadFile("config.json")
	if err != nil {
		return err
	}
	var machine struct {
		Boot struct {
			Args string `json:"boot_args"`
		} `json:"boot-source"`
		VSock struct {
			Path string `json:"uds_path"`
		} `json:"vsock"`
	}
	if err = json.Unmarshal(data, &machine); err != nil {
		return err
	}
	_, id, ok := strings.Cut(machine.Boot.Args, guest.IdentityArg)
	if !ok {
		return errors.New("missing guest identity")
	}
	if err = installActions(); err != nil {
		return err
	}
	listener, err := net.Listen("unix", machine.VSock.Path)
	if err != nil {
		return err
	}
	timer := time.AfterFunc(15*time.Second, func() { _ = listener.Close() })
	defer timer.Stop()
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	return guest.Serve(vsock{listener}, id, dir)
}

func installActions() error {
	const listener = `#!/bin/sh
set -eu
test "$1" = run
test "$ACTIONS_RUNNER_INPUT_JITCONFIG" = guest-once-only
unset ACTIONS_RUNNER_INPUT_JITCONFIG
exec ./bin/Runner.Worker
`
	const worker = `#!/bin/sh
set -e
test -z "$ACTIONS_RUNNER_INPUT_JITCONFIG"
printf '%s\n' completed >> ../../outcome
`
	if err := os.Mkdir("bin", 0700); err != nil {
		return err
	}
	if err := os.WriteFile("bin/Runner.Listener", []byte(listener), 0700); err != nil {
		return err
	}
	return os.WriteFile("bin/Runner.Worker", []byte(worker), 0700)
}
