package guest

import (
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// The Actions listener cancels a dispatched worker when interrupted. Checking
// processes or hooks and then signalling it would race with job dispatch.
// Interpose at the executable the listener uses to start a worker instead.
// Exactly one of the worker and an idle-stop request can claim this guest.
type workerGate struct {
	net.Listener
	claimed atomic.Bool
}

func (gate *workerGate) reserve() bool {
	return gate.claimed.CompareAndSwap(false, true)
}

func installGate(bin string) (*workerGate, error) {
	helper, err := os.Executable()
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"Runner.Listener", "Runner.Worker"} {
		info, err := os.Stat(filepath.Join(bin, name))
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return nil, errors.New("missing executable in Actions runner directory")
		}
	}
	// Link exclusively so an accidental service restart cannot rearm a guest.
	worker := filepath.Join(bin, "Runner.Worker")
	if err := os.Link(worker, worker+".real"); err != nil {
		return nil, err
	}
	if err := os.Remove(worker); err != nil {
		return nil, err
	}
	if err := os.Symlink(helper, worker); err != nil {
		return nil, err
	}
	listener, err := net.Listen("unix", filepath.Join(bin, ".worker.sock"))
	if err != nil {
		return nil, err
	}
	gate := &workerGate{Listener: listener}
	go gate.admit()
	return gate, nil
}

func (gate *workerGate) admit() {
	conn, err := gate.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_ = gate.Close()
	if gate.reserve() {
		_, _ = conn.Write([]byte{1})
	}
}

// Worker runs as bin/Runner.Worker. Preserve the listener's inherited IPC
// descriptors and arguments when replacing this process with the real worker.
func Worker(args []string) error {
	bin := filepath.Dir(args[0])
	conn, err := net.DialTimeout("unix", filepath.Join(bin, ".worker.sock"), 5*time.Second)
	if err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var permission [1]byte
	_, err = io.ReadFull(conn, permission[:])
	_ = conn.Close()
	if err != nil || permission[0] != 1 {
		return errors.New("guest is retiring")
	}
	return unix.Exec(filepath.Join(bin, "Runner.Worker.real"), args, os.Environ())
}
