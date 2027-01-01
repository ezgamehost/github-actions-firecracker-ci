// Package guest runs a single Actions listener in a disposable Firecracker guest.
package guest

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	Port        = 10789
	IdentityArg = "firecracker_ci.vm="
	// Linux limits a single environment entry to 128 KiB with 4 KiB pages.
	maxConfig = 120 << 10
)

// ValidConfig checks framing and size without decoding or logging credentials.
func ValidConfig(encoded string) bool {
	return len(encoded) > 0 && len(encoded) <= maxConfig &&
		!strings.ContainsAny(encoded, "\x00 \t\r\n")
}

// Connection is one host-initiated vsock stream.
type Connection interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// Listener accepts only connections from the host.
type Listener interface {
	Accept() (Connection, error)
	Close() error
}

type service struct {
	listener Listener
	identity string
	dir      string
	gate     *workerGate
	process  *os.Process
	done     chan struct{}
}

// Serve handles requests in order so a stale ready response can never authorize
// retiring a newly started job. Closing the listener ends this guest's service.
func Serve(listener Listener, identity, dir string) error {
	defer func() { _ = listener.Close() }()
	for _, name := range []string{".runner", ".credentials", ".credentials_rsaparams", ".service"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("expected a clean, unconfigured runner directory")
		}
	}
	gate, err := installGate(filepath.Join(dir, "bin"))
	if err != nil {
		return err
	}
	defer func() { _ = gate.Close() }()
	svc := &service{
		listener: listener, identity: identity, dir: dir, gate: gate, done: make(chan struct{}),
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			if svc.process != nil {
				// Losing the control channel is not permission to interrupt a job.
				<-svc.done
				return nil
			}
			return err
		}
		stop := svc.handle(conn)
		_ = conn.Close()
		if stop {
			return nil
		}
	}
}

func (svc *service) handle(conn Connection) bool {
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return false
	}
	state := "ready"
	if svc.process != nil {
		state = "running"
	}
	if _, err := fmt.Fprintf(conn, "FC1 %s %s\n", svc.identity, state); err != nil {
		return false
	}
	reader := bufio.NewReader(io.LimitReader(conn, int64(maxConfig+len("start \n"))))
	line, err := reader.ReadString('\n')
	if err != nil {
		// Inspection needs only the greeting. EOF is also safe mid-request.
		return false
	}
	if line == "stop\n" {
		if !svc.stopIdle() {
			_, _ = io.WriteString(conn, "busy\n")
			return false
		}
		_, _ = io.WriteString(conn, "stopped\n")
		return true
	}
	encoded, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "start ")
	if !ok || !ValidConfig(encoded) || svc.process != nil {
		_, _ = io.WriteString(conn, "rejected\n")
		return false
	}
	if err := svc.start(encoded); err != nil {
		_, _ = io.WriteString(conn, "failed\n")
		return true
	}
	_, _ = io.WriteString(conn, "started\n")
	return false
}

func (svc *service) start(encoded string) error {
	cmd := exec.Command(filepath.Join(svc.dir, "bin", "Runner.Listener"), "run")
	cmd.Dir = svc.dir
	// The listener masks and removes ACTIONS_RUNNER_INPUT_* before dispatch.
	// Never use --jitconfig, run.sh (which can restart), or a shell here.
	cmd.Env = append(os.Environ(), "ACTIONS_RUNNER_INPUT_JITCONFIG="+encoded)
	if err := cmd.Start(); err != nil {
		return err
	}
	cmd.Env = nil
	svc.process = cmd.Process
	go func() {
		_ = cmd.Wait()
		close(svc.done)
		_ = svc.listener.Close()
	}()
	return nil
}

func (svc *service) stopIdle() bool {
	if svc.process == nil {
		return true
	}
	if !svc.gate.reserve() {
		return false
	}
	_ = svc.process.Signal(os.Interrupt)
	select {
	case <-svc.done:
	case <-time.After(4 * time.Second):
		_ = svc.process.Kill()
		<-svc.done
	}
	return true
}
