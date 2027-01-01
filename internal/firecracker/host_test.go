package firecracker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/firecracker"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

type sandbox struct {
	root string
	cfg  config.Firecracker
}

func newSandbox(t *testing.T) sandbox {
	t.Helper()
	t.Setenv("CONTROLLER_SECRET", "host-only")
	dir, err := os.MkdirTemp("/tmp", "fc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Firecracker{
		Binary: binary, RootFS: filepath.Join(dir, "image"), Kernel: filepath.Join(dir, "kernel"),
		BootArgs: "reboot=k", VCPUs: 2, MemoryMiB: 1024, Taps: []string{"tap0", "tap1"},
	}
	fixtures, err := filepath.Abs("../guest/testdata")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, cfg.Kernel, fixtures)
	writeFile(t, cfg.RootFS, "clean")
	return sandbox{root: dir, cfg: cfg}
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (box sandbox) open(t *testing.T) *firecracker.Host {
	t.Helper()
	host, err := firecracker.New(box.cfg, box.root)
	if err != nil {
		t.Fatal(err)
	}
	return host
}

func (box sandbox) boot(t *testing.T, vm runner.VM) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	host := box.open(t)
	if err := host.Boot(ctx, vm); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(box.root, "vms", vm.ID)
	t.Cleanup(func() {
		if _, err := os.Stat(dir); err == nil {
			writeFile(t, filepath.Join(dir, "fault"), "")
			writeFile(t, filepath.Join(dir, "finish"), "")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _ = host.StopIdle(ctx, vm)
		}
	})
	return dir
}

func expectStatus(t *testing.T, host runner.Host, vm runner.VM, want runner.VMStatus) {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for {
		got, err := host.Inspect(t.Context(), vm)
		if err == nil && got == want {
			return
		}
		if want != runner.Exited || time.Now().After(until) {
			t.Fatalf("VM state = %q (%v), want %q", got, err, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	until := time.Now().Add(10 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && string(data) == want {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("expected %s to contain %q (%v)", path, want, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHostRetainsBusyGuestAcrossRestart(t *testing.T) {
	box := newSandbox(t)
	ctx := t.Context()
	vm := runner.VM{ID: "busy", Slot: 1}
	host := box.open(t)
	expectStatus(t, host, vm, runner.Missing)
	dir := box.boot(t, vm)
	expectStatus(t, host, vm, runner.Ready)
	if err := host.Boot(ctx, vm); err == nil {
		t.Fatal("duplicate boot replaced guest")
	}
	if err := host.Start(ctx, vm, "private-fixture"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "dispatch"), "")
	expectFile(t, filepath.Join(dir, "worker"), "running\n")
	recovered := box.open(t)
	expectStatus(t, recovered, vm, runner.Running)
	if err := recovered.Start(ctx, vm, "private-fixture"); err == nil {
		t.Fatal("duplicate JIT delivery allowed")
	}
	if err := recovered.Cleanup(ctx, vm); err == nil {
		t.Fatal("cleaned up a busy VM")
	}
	if stopped, err := recovered.StopIdle(ctx, vm); stopped || err != nil {
		t.Fatalf("busy guest stopped = %v (%v)", stopped, err)
	}
	writeFile(t, filepath.Join(dir, "finish"), "")
	expectStatus(t, recovered, vm, runner.Exited)
	expectFile(t, filepath.Join(dir, "result"), "finished\n")
	expectFile(t, filepath.Join(dir, "listeners"), "started\n")
	if err := recovered.Cleanup(ctx, vm); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, recovered, vm, runner.Missing)
	if err := recovered.Cleanup(ctx, vm); err != nil {
		t.Fatalf("repeated cleanup: %v", err)
	}
}

func TestHostIsolatesWritableDisksAndRetiresIdleGuests(t *testing.T) {
	box := newSandbox(t)
	ctx := t.Context()
	first := runner.VM{ID: "first", Slot: 0}
	second := runner.VM{ID: "second", Slot: 1}
	dir1, dir2 := box.boot(t, first), box.boot(t, second)
	host := box.open(t)
	expectFile(t, filepath.Join(dir1, "rootfs.ext4"), first.ID)
	expectFile(t, filepath.Join(dir2, "rootfs.ext4"), second.ID)
	expectFile(t, box.cfg.RootFS, "clean")
	if err := host.Cleanup(ctx, first); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, host, first, runner.Missing)
	expectStatus(t, host, second, runner.Ready)
	if err := host.Start(ctx, second, "private-fixture"); err != nil {
		t.Fatal(err)
	}
	expectFile(t, filepath.Join(dir2, "listeners"), "started\n")
	for _, name := range []string{"", "config.json", "sent", "rootfs.ext4"} {
		path := filepath.Join(dir2, name)
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("unsafe VM state permissions for %s", name)
		}
		if !info.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil || strings.Contains(string(data), "private-fixture") {
				t.Fatalf("unreadable or secret-bearing host state %s", name)
			}
		}
	}
	if stopped, err := host.StopIdle(ctx, second); !stopped || err != nil {
		t.Fatalf("idle guest stopped = %v (%v)", stopped, err)
	}
	expectStatus(t, host, second, runner.Exited)
	if err := host.Cleanup(ctx, second); err != nil {
		t.Fatal(err)
	}
}

func TestHostRefusesUnverifiedGuestAndRecoversCrash(t *testing.T) {
	box := newSandbox(t)
	ctx := t.Context()
	vm := runner.VM{ID: "ownership"}
	dir := box.boot(t, vm)
	host := box.open(t)
	if err := host.Start(ctx, runner.VM{ID: vm.ID, Slot: 1}, "private-fixture"); err == nil {
		t.Fatal("delivered to the wrong slot")
	}
	for _, fault := range []string{"bad-handshake", "wrong-guest"} {
		writeFile(t, filepath.Join(dir, "fault"), fault)
		if err := host.Start(ctx, vm, "private-fixture"); err == nil {
			t.Fatal("delivered without verified identity")
		}
		if err := host.Cleanup(ctx, vm); err == nil {
			t.Fatal("removed a live VM with uncertain identity")
		}
	}
	writeFile(t, filepath.Join(dir, "fault"), "")
	expectStatus(t, host, vm, runner.Ready)
	writeFile(t, filepath.Join(dir, "fault"), "crash")
	recovered := box.open(t)
	expectStatus(t, recovered, vm, runner.Exited)
	if err := recovered.Start(ctx, vm, "private-fixture"); err == nil {
		t.Fatal("delivered after VMM crash")
	}
	if err := recovered.Cleanup(ctx, vm); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, recovered, vm, runner.Missing)
}

func TestHostNeverRetriesAmbiguousStart(t *testing.T) {
	for _, fault := range []string{"lost-ack", "reject"} {
		t.Run(fault, func(t *testing.T) {
			box := newSandbox(t)
			ctx := t.Context()
			vm := runner.VM{ID: "lost"}
			dir := box.boot(t, vm)
			writeFile(t, filepath.Join(dir, "fault"), fault)
			host := box.open(t)
			err := host.Start(ctx, vm, "private-fixture")
			if err == nil || strings.Contains(err.Error(), "private-fixture") {
				t.Fatal("expected a redacted delivery failure")
			}
			writeFile(t, filepath.Join(dir, "fault"), "")
			recovered := box.open(t)
			expectStatus(t, recovered, vm, runner.Running)
			if err := recovered.Start(ctx, vm, "private-fixture"); err == nil {
				t.Fatal("retried ambiguous delivery")
			}
			expectFile(t, filepath.Join(dir, "listeners"), "started\n")
			writeFile(t, filepath.Join(dir, "finish"), "")
			expectStatus(t, recovered, vm, runner.Exited)
			if err := recovered.Cleanup(ctx, vm); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestHostRejectsUnsafeStateAndInvalidReservations(t *testing.T) {
	box := newSandbox(t)
	ctx := t.Context()
	host := box.open(t)
	vm := runner.VM{ID: "../image"}
	if err := host.Boot(ctx, vm); err == nil {
		t.Fatal("invalid VM directory accepted")
	}
	if _, err := host.Inspect(ctx, vm); err == nil {
		t.Fatal("inspected an escaped path")
	}
	if err := host.Cleanup(ctx, vm); err == nil {
		t.Fatal("cleaned up an escaped path")
	}
	if stopped, err := host.StopIdle(ctx, vm); err == nil || stopped {
		t.Fatal("retired an invalid VM")
	}
	if err := host.Start(ctx, vm, "private-fixture"); err == nil {
		t.Fatal("sent JIT to an invalid VM")
	}
	for _, slot := range []int{-1, 2} {
		if err := host.Boot(ctx, runner.VM{ID: "guest", Slot: slot}); err == nil {
			t.Fatalf("accepted slot %d", slot)
		}
	}
	if err := os.Chmod(filepath.Join(box.root, "vms"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := firecracker.New(box.cfg, box.root); err == nil {
		t.Fatal("accepted publicly accessible VMM directory")
	}
	expectFile(t, box.cfg.RootFS, "clean")
}

func TestFailedBootLeavesNoWritableDisk(t *testing.T) {
	box := newSandbox(t)
	vm := runner.VM{ID: "boot"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	host := box.open(t)
	if err := host.Boot(ctx, vm); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled boot = %v", err)
	}
	expectStatus(t, host, vm, runner.Missing)
	for _, path := range []*string{&box.cfg.Kernel, &box.cfg.Binary, &box.cfg.RootFS} {
		*path = filepath.Join(box.root, "absent")
		host := box.open(t)
		if err := host.Boot(t.Context(), vm); err == nil {
			t.Fatal("boot succeeded with missing file")
		}
		expectStatus(t, host, vm, runner.Missing)
	}
}

func TestLostStartCannotBeReplayedToReadyGuest(t *testing.T) {
	box := newSandbox(t)
	ctx := t.Context()
	vm := runner.VM{ID: "undelivered"}
	dir := box.boot(t, vm)
	host := box.open(t)
	for _, encoded := range []string{"", "injected\nstop", strings.Repeat("x", 128<<10)} {
		if err := host.Start(ctx, vm, encoded); err == nil {
			t.Fatal("accepted malformed configuration")
		}
	}
	writeFile(t, filepath.Join(dir, "fault"), "lost-request")
	if err := host.Start(ctx, vm, "private-fixture"); err == nil {
		t.Fatal("start acknowledged on a broken connection")
	}
	writeFile(t, filepath.Join(dir, "fault"), "")
	recovered := box.open(t)
	expectStatus(t, recovered, vm, runner.Ready)
	if err := recovered.Start(ctx, vm, "private-fixture"); err == nil {
		t.Fatal("spent permit was reissued after restart")
	}
	if err := recovered.Cleanup(ctx, vm); err != nil {
		t.Fatal(err)
	}
}

func TestBootRequiresLifetimeLockAndHonorsCancellation(t *testing.T) {
	box := newSandbox(t)
	host := box.open(t)
	vm := runner.VM{ID: "unlocked"}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	err := host.Boot(ctx, vm)
	if err == nil || !strings.Contains(err.Error(), "lifetime lock") {
		t.Fatalf("expected rejection of unlocked VMM, got %v", err)
	}
	expectStatus(t, host, vm, runner.Missing)
	vm.ID = "slow"
	done := make(chan error, 1)
	go func() { done <- host.Boot(ctx, vm) }()
	expectFile(t, filepath.Join(box.root, "vms", vm.ID, "rootfs.ext4"), vm.ID)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelling a boot = %v", err)
	}
	expectStatus(t, host, vm, runner.Missing)
}

func TestHostOpensOnlySafeSocketPaths(t *testing.T) {
	box := newSandbox(t)
	if _, err := firecracker.New(box.cfg, "relative"); err == nil {
		t.Fatal("accepted a relative path")
	}
	if _, err := firecracker.New(box.cfg, box.cfg.RootFS); err == nil {
		t.Fatal("accepted a regular file as state storage")
	}
	cfg := box.cfg
	cfg.BootArgs += " firecracker_ci.vm=wrong.1"
	if _, err := firecracker.New(cfg, box.root); err == nil {
		t.Fatal("accepted an ambiguous identity")
	}
	host, err := firecracker.New(box.cfg, filepath.Join(box.root, strings.Repeat("a", 100)))
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Boot(t.Context(), runner.VM{ID: "guest"}); err == nil {
		t.Fatal("accepted a socket path longer than sockaddr_un")
	}
}

func TestConcurrentStartsLaunchOneListener(t *testing.T) {
	box := newSandbox(t)
	host := box.open(t)
	vm := runner.VM{ID: "concurrent"}
	dir := box.boot(t, vm)
	results := make(chan error, 4)
	for range cap(results) {
		go func() { results <- host.Start(t.Context(), vm, "private-fixture") }()
	}
	successes := 0
	for range cap(results) {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 {
		t.Fatalf("accepted %d concurrent starts", successes)
	}
	expectFile(t, filepath.Join(dir, "listeners"), "started\n")
	writeFile(t, filepath.Join(dir, "finish"), "")
	expectStatus(t, host, vm, runner.Exited)
	if err := host.Cleanup(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
}
