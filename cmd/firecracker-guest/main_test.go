package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMain(tests *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "Runner.Worker", "firecracker-guest":
		main()
		os.Exit(0)
	}
	os.Exit(tests.Run())
}

func TestGuestCommandRefusesUnprovisionedHost(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable)
	cmd.Args[0] = "firecracker-guest"
	cmd.Dir = t.TempDir()
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(output) == 0 {
		t.Fatalf("unprovisioned guest exited with %v, output %q", err, output)
	}
	if runtime.GOOS != "linux" && !strings.Contains(string(output), "Linux AF_VSOCK") {
		t.Fatalf("missing platform diagnostic: %q", output)
	}
}

// The Actions listener passes two open handles by number to Runner.Worker.
// Re-exec the command via the worker symlink and test the full process handoff.
func TestWorkerPreservesJobChannelOnlyAfterPermission(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "worker-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(executable, filepath.Join(dir, "Runner.Worker")); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("testdata/Runner.Worker.real")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Runner.Worker.real"), script, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Run("admitted", func(t *testing.T) { launchWorker(t, dir, 1) })
	t.Run("retiring", func(t *testing.T) { launchWorker(t, dir, 0) })
}

func launchWorker(t *testing.T, dir string, permission byte) {
	t.Helper()
	socket := &net.UnixAddr{Net: "unix", Name: filepath.Join(dir, ".worker.sock")}
	gate, err := net.ListenUnix("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gate.Close() }()
	if err := gate.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(dir, "Runner.Worker"), "spawnclient", "3", "4")
	in, out := jobChannel(t)
	cmd.ExtraFiles = []*os.File{in, out}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	conn, err := gate.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte{permission}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	err = cmd.Wait()
	data, readErr := os.ReadFile(out.Name())
	if readErr != nil {
		t.Fatal(readErr)
	}
	if permission == 0 {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(data) != 0 {
			t.Fatalf("denied worker wrote %q, exit %v", data, err)
		}
		return
	}
	if err != nil || string(data) != "accepted\n" {
		t.Fatalf("worker response %q, exit %v", data, err)
	}
}

func jobChannel(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "request")
	if err := os.WriteFile(path, []byte("job\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close() })
	out, err := os.Create(filepath.Join(dir, "reply"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	return in, out
}
