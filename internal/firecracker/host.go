// Package firecracker manages one disposable microVM per runner reservation.
package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

var validID = regexp.MustCompile(`^[a-z0-9]{1,32}$`)

// Host owns the VM subdirectory of one controller's private state directory.
type Host struct {
	cfg config.Firecracker
	dir string
}

var _ runner.Host = (*Host)(nil)

// New opens the private VM directory. Existing guests retain their disks and sockets.
func New(cfg config.Firecracker, stateDir string) (*Host, error) {
	if !filepath.IsAbs(stateDir) {
		return nil, errors.New("firecracker state directory must be absolute")
	}
	if strings.Contains(cfg.BootArgs, guest.IdentityArg) {
		return nil, errors.New("boot arguments contain the reserved guest identity")
	}
	dir := filepath.Join(stateDir, "vms")
	for _, path := range []string{stateDir, dir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		if err := privateDirectory(path); err != nil {
			return nil, err
		}
	}
	return &Host{cfg: cfg, dir: dir}, nil
}

func privateDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("expected a private directory at %s", path)
	}
	return nil
}

type instance struct {
	dir      string
	identity string
}

func (h *Host) instance(vm runner.VM) (instance, error) {
	if !validID.MatchString(vm.ID) || vm.Slot < 0 || vm.Slot >= len(h.cfg.Taps) {
		return instance{}, errors.New("invalid Firecracker VM ID or slot")
	}
	return instance{
		dir:      filepath.Join(h.dir, vm.ID),
		identity: fmt.Sprintf("%s.%d", vm.ID, vm.Slot),
	}, nil
}

func (inst instance) path(name string) string {
	return filepath.Join(inst.dir, name)
}

// Boot never attaches to an existing VM. Only a successful boot creates a delivery permit.
func (h *Host) Boot(ctx context.Context, vm runner.VM) error {
	inst, err := h.instance(vm)
	if err != nil {
		return err
	}
	if len(inst.path("vsock")) >= len(unix.RawSockaddrUnix{}.Path) {
		return errors.New("state directory path too long for Firecracker vsock")
	}
	if err := os.Mkdir(inst.dir, 0o700); err != nil {
		return err
	}
	if err := h.boot(ctx, inst, vm); err != nil {
		return errors.Join(err, os.RemoveAll(inst.dir))
	}
	return nil
}

// Start consumes the permit before writing any JIT bytes. Even a lost acknowledgement
// or a controller restart must never cause a second delivery.
func (h *Host) Start(ctx context.Context, vm runner.VM, encoded string) error {
	if !guest.ValidConfig(encoded) {
		return errors.New("invalid JIT configuration")
	}
	inst, err := h.instance(vm)
	if err != nil {
		return err
	}
	_, err = inst.exchange(ctx, start, encoded)
	return err
}

// Inspect treats a live VM with an unreachable helper as unknown, never as exited.
func (h *Host) Inspect(ctx context.Context, vm runner.VM) (runner.VMStatus, error) {
	inst, err := h.instance(vm)
	if err != nil {
		return "", err
	}
	return inst.exchange(ctx, inspect, "")
}

// StopIdle returns true only once the guest has stopped and Firecracker has exited.
func (h *Host) StopIdle(ctx context.Context, vm runner.VM) (bool, error) {
	inst, err := h.instance(vm)
	if err != nil {
		return false, err
	}
	status, err := inst.exchange(ctx, drain, "")
	return err == nil && status != runner.Running, err
}

// Cleanup only discards a clean, unregistered guest or an already-dead VM.
// A live listener must finish or be retired by StopIdle first.
func (h *Host) Cleanup(ctx context.Context, vm runner.VM) error {
	inst, err := h.instance(vm)
	if err != nil {
		return err
	}
	status, err := inst.exchange(ctx, discard, "")
	if err != nil {
		return err
	}
	if status == runner.Running {
		return errors.New("refusing to clean up an active runner")
	}
	if status == runner.Missing {
		return nil
	}
	return os.RemoveAll(inst.dir)
}

// The VMM inherits an exclusively locked descriptor for its own directory. A
// crash releases the lock even when the controller has already gone away. No
// operation after boot sends a signal to a potentially recycled process ID.
func (inst instance) alive() (bool, error) {
	if err := privateDirectory(inst.dir); err != nil {
		return false, err
	}
	dir, err := os.Open(inst.dir)
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	err = unix.Flock(int(dir.Fd()), unix.LOCK_SH|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return true, nil
	}
	return false, err
}

func (inst instance) waitExit(ctx context.Context) (runner.VMStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		alive, err := inst.alive()
		if err != nil {
			return "", err
		}
		if !alive {
			return runner.Exited, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("waiting for Firecracker exit: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
