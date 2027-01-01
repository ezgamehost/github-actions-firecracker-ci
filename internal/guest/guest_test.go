package guest_test

import (
	"bufio"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
)

// The supervisor interposes its own executable at the listener's worker path.
// Dispatch that invocation exactly as cmd/firecracker-guest would.
func TestMain(tests *testing.M) {
	if filepath.Base(os.Args[0]) == "Runner.Worker" {
		if guest.Worker(os.Args) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(tests.Run())
}

type localControl struct{ net.Listener }

func (control localControl) Accept() (guest.Connection, error) {
	return control.Listener.Accept()
}

type machine struct {
	dir     string
	control localControl
	exit    chan error
}

func newMachine(t *testing.T) machine {
	t.Helper()
	// macOS gives t.TempDir a prefix longer than a Unix socket address.
	dir, err := os.MkdirTemp("/tmp", "guest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Runner.Listener", "Runner.Worker"} {
		script, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "bin", name), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	socket, err := net.Listen("unix", filepath.Join(dir, "control"))
	if err != nil {
		t.Fatal(err)
	}
	vm := machine{dir: dir, control: localControl{socket}, exit: make(chan error, 1)}
	go func() {
		vm.exit <- guest.Serve(vm.control, "foo.1", dir)
		close(vm.exit)
	}()
	t.Cleanup(func() {
		vm.touch(t, "finish")
		_ = vm.control.Close()
		select {
		case err := <-vm.exit:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("guest failed to exit")
		}
	})
	return vm
}

func (vm machine) touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(vm.dir, name), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (vm machine) expectFile(t *testing.T, name, want string) {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(filepath.Join(vm.dir, name))
		if err == nil && string(data) == want {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("waiting for %s = %q, got %q (%v)", name, want, data, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (vm machine) request(t *testing.T, state, request, want string) {
	t.Helper()
	conn, err := net.DialTimeout("unix", vm.control.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	if hello, err := reader.ReadString('\n'); err != nil || hello != "FC1 foo.1 "+state+"\n" {
		t.Fatalf("guest greeting %q, error %v", hello, err)
	}
	if request == "" {
		return
	}
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatal(err)
	}
	if want != "" {
		if reply, err := reader.ReadString('\n'); err != nil || reply != want+"\n" {
			t.Fatalf("guest reply %q, want %q (%v)", reply, want, err)
		}
	}
}

func (vm machine) expectExit(t *testing.T) {
	t.Helper()
	select {
	case err := <-vm.exit:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("guest did not exit")
	}
}

func TestGuestRunsOnceAndNeverInterruptsWorker(t *testing.T) {
	vm := newMachine(t)
	vm.request(t, "ready", "", "")
	vm.request(t, "ready", "start private-fixture\n", "started")
	vm.expectFile(t, "listeners", "started\n")
	vm.request(t, "running", "start replay\n", "rejected")
	vm.touch(t, "dispatch")
	vm.expectFile(t, "worker", "running\n")
	vm.request(t, "running", "stop\n", "busy")
	vm.request(t, "running", "stop\n", "busy")
	// Even losing the control socket must leave the worker intact.
	_ = vm.control.Close()
	vm.touch(t, "finish")
	vm.expectExit(t)
	vm.expectFile(t, "result", "finished\n")
	vm.expectFile(t, "listeners", "started\n")
}

func TestGuestRetiresBeforeAndAfterRegistration(t *testing.T) {
	t.Run("before registration", func(t *testing.T) {
		vm := newMachine(t)
		vm.request(t, "ready", "stop\n", "stopped")
		vm.expectExit(t)
	})
	t.Run("idle listener", func(t *testing.T) {
		vm := newMachine(t)
		vm.request(t, "ready", "start private-fixture\n", "started")
		vm.expectFile(t, "listeners", "started\n")
		vm.request(t, "running", "stop\n", "stopped")
		vm.expectExit(t)
		if _, err := os.Stat(filepath.Join(vm.dir, "worker")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("worker started after retirement")
		}
	})
}

func TestGuestProtocolFailures(t *testing.T) {
	vm := newMachine(t)
	vm.request(t, "ready", "start partial", "")
	vm.request(t, "ready", "start "+strings.Repeat("a", 120<<10)+"b", "")
	for _, request := range []string{"start ", "start a b", "start a\x00b", "reset"} {
		vm.request(t, "ready", request+"\n", "rejected")
	}
	// An accepted start that fails to execute still retires the guest.
	if err := os.Remove(filepath.Join(vm.dir, "bin", "Runner.Listener")); err != nil {
		t.Fatal(err)
	}
	vm.request(t, "ready", "start private-fixture\n", "failed")
	vm.expectExit(t)
}

func TestGuestListenerExitDisarmsImage(t *testing.T) {
	vm := newMachine(t)
	vm.touch(t, "finish")
	vm.request(t, "ready", "start private-fixture\n", "started")
	vm.expectExit(t)
	vm.expectFile(t, "listeners", "started\n")
	control, err := net.Listen("unix", filepath.Join(vm.dir, "restart"))
	if err != nil {
		t.Fatal(err)
	}
	if err := guest.Serve(localControl{control}, "foo.1", vm.dir); err == nil {
		t.Fatal("guest restarted with spent credentials")
	}
}

func TestGuestRejectsIncompleteAndPreviouslyConfiguredImages(t *testing.T) {
	files := []string{"", ".runner", ".credentials", ".credentials_rsaparams", ".service"}
	for _, file := range files {
		rejectImage(t, file)
	}
}

func rejectImage(t *testing.T, file string) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "image-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if file != "" {
		if err := os.WriteFile(
			filepath.Join(dir, file),
			[]byte("old-secret"),
			0o600,
		); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "control"))
	if err != nil {
		t.Fatal(err)
	}
	err = guest.Serve(localControl{listener}, "foo.1", dir)
	if err == nil || strings.Contains(err.Error(), "old-secret") {
		t.Fatal("expected a redacted image error")
	}
	if file != "" && !strings.Contains(err.Error(), "unconfigured") {
		t.Fatalf("guest did not reject %s before setup: %v", file, err)
	}
}

// A grant cannot be returned. Even if a damaged image prevents exec, the
// supervisor must wait for the listener's own failure handling to finish.
func TestFailedWorkerHandoffDoesNotReopenAdmission(t *testing.T) {
	vm := newMachine(t)
	vm.request(t, "ready", "start private-fixture\n", "started")
	vm.expectFile(t, "listeners", "started\n")
	worker := filepath.Join(vm.dir, "bin", "Runner.Worker")
	if err := os.Remove(worker + ".real"); err != nil {
		t.Fatal(err)
	}
	args := []string{worker, "spawnclient", "3", "4"}
	if err := guest.Worker(args); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a missing worker binary, got %v", err)
	}
	vm.request(t, "running", "stop\n", "busy")
	if err := guest.Worker(args); err == nil {
		t.Fatal("worker was admitted twice")
	}
	vm.touch(t, "finish")
	vm.expectExit(t)
}
