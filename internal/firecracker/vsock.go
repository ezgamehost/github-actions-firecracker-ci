package firecracker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

type operation int

const (
	inspect operation = iota
	start
	drain
	discard
)

func (inst instance) exchange(
	ctx context.Context, op operation, encoded string,
) (runner.VMStatus, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	alive, err := inst.alive()
	if errors.Is(err, os.ErrNotExist) && op != start {
		return runner.Missing, nil
	}
	if err != nil {
		return "", err
	}
	if !alive {
		if op == start {
			return "", errors.New("cannot start an exited guest")
		}
		return runner.Exited, nil
	}
	status, err := inst.request(ctx, op, encoded)
	if err != nil {
		return "", fmt.Errorf("contact Firecracker guest: %w", err)
	}
	if status == runner.Exited {
		return inst.waitExit(ctx)
	}
	return status, nil
}

func (inst instance) request(
	ctx context.Context, op operation, encoded string,
) (runner.VMStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", inst.path("vsock"))
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	// Guest-controlled text is size limited and never copied into diagnostics.
	replies := bufio.NewReader(io.LimitReader(conn, 256))
	status, err := inst.hello(conn, replies)
	if err != nil || op == inspect || (op == discard && status == runner.Running) {
		return status, err
	}
	if op == start {
		if err := inst.deliver(ctx, conn, status, encoded); err != nil {
			return "", err
		}
	} else if _, err := io.WriteString(conn, "stop\n"); err != nil {
		return "", err
	}
	reply, err := replies.ReadString('\n')
	if err != nil {
		return "", err
	}
	switch {
	case op == start && reply == "started\n", op == drain && reply == "busy\n":
		return runner.Running, nil
	case op != start && reply == "stopped\n":
		return runner.Exited, nil
	default:
		return "", errors.New("guest rejected request")
	}
}

func (inst instance) deliver(
	ctx context.Context,
	conn io.Writer,
	status runner.VMStatus,
	encoded string,
) error {
	if status != runner.Ready {
		return errors.New("guest has already started")
	}
	if err := os.Rename(inst.path("pending"), inst.path("sent")); err != nil {
		return errors.New("guest has no unused delivery permit")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := io.WriteString(conn, "start "+encoded+"\n")
	return err
}

func (inst instance) hello(conn io.Writer, replies *bufio.Reader) (runner.VMStatus, error) {
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", guest.Port); err != nil {
		return "", err
	}
	line, err := replies.ReadString('\n')
	if err != nil {
		return "", err
	}
	// Firecracker replies with its own allocated port, not the guest port.
	port, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "OK ")
	if _, err := strconv.ParseUint(port, 10, 32); !ok || err != nil {
		return "", errors.New("invalid Firecracker vsock acknowledgement")
	}
	line, err = replies.ReadString('\n')
	if err != nil {
		return "", err
	}
	switch line {
	case "FC1 " + inst.identity + " ready\n":
		return runner.Ready, nil
	case "FC1 " + inst.identity + " running\n":
		return runner.Running, nil
	default:
		return "", errors.New("unexpected guest identity or state")
	}
}
