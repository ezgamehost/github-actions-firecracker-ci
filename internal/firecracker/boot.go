package firecracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/guest"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

func (h *Host) boot(ctx context.Context, inst instance, vm runner.VM) error {
	cmd, err := h.launch(ctx, inst, vm)
	if err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	if err := inst.waitReady(ctx, done); err != nil {
		_ = cmd.Process.Kill()
		<-done
		return err
	}
	return nil
}

func (h *Host) launch(ctx context.Context, inst instance, vm runner.VM) (*exec.Cmd, error) {
	dir, err := os.Open(inst.dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, err
	}
	if err := copyRoot(ctx, h.cfg.RootFS, inst.path("rootfs.ext4")); err != nil {
		return nil, fmt.Errorf("prepare guest disk: %w", err)
	}
	if err := h.writeConfig(inst, vm.Slot); err != nil {
		return nil, err
	}
	// A controller shutdown must not interrupt running jobs. The controller
	// only owns termination of this process while waiting for the first hello.
	cmd := exec.Command(h.cfg.Binary, "--no-api", "--config-file", inst.path("config.json"),
		"--id", vm.ID)
	cmd.Dir = inst.dir
	cmd.ExtraFiles = []*os.File{dir}
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("launch Firecracker: %w", err)
	}
	return cmd, nil
}

func (inst instance) waitReady(ctx context.Context, done <-chan struct{}) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		status, err := inst.request(ctx, inspect, "")
		if err == nil && status == runner.Ready {
			alive, err := inst.alive()
			if err != nil {
				return err
			}
			if !alive {
				return errors.New("microVM did not retain its lifetime lock")
			}
			return os.WriteFile(inst.path("pending"), nil, 0o600)
		}
		select {
		case <-done:
			return errors.New("microVM exited before the guest was ready")
		case <-ctx.Done():
			return fmt.Errorf("waiting for Firecracker guest: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (h *Host) writeConfig(inst instance, slot int) error {
	mac := net.HardwareAddr{
		2,
		0xfc,
		byte(slot >> 24),
		byte(slot >> 16),
		byte(slot >> 8),
		byte(slot),
	}
	bootArgs := h.cfg.BootArgs + " " + guest.IdentityArg + inst.identity
	cfg := map[string]any{
		"boot-source": map[string]any{
			"kernel_image_path": h.cfg.Kernel,
			"boot_args":         bootArgs,
		},
		"machine-config": map[string]any{
			"vcpu_count":   h.cfg.VCPUs,
			"mem_size_mib": h.cfg.MemoryMiB,
		},
		"drives": []map[string]any{{
			"drive_id":       "rootfs",
			"path_on_host":   inst.path("rootfs.ext4"),
			"is_root_device": true,
			"is_read_only":   false,
		}},
		"network-interfaces": []map[string]string{{
			"iface_id":      "eth0",
			"host_dev_name": h.cfg.Taps[slot],
			"guest_mac":     mac.String(),
		}},
		"vsock": map[string]any{"guest_cid": 3 + slot, "uds_path": inst.path("vsock")},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(inst.path("config.json"), data, 0o600)
}

func copyRoot(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	// Check cancellation between kernel-assisted copies of large disk images.
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		_, err := io.CopyN(out, in, 16<<20)
		if errors.Is(err, io.EOF) {
			return out.Close()
		}
		if err != nil {
			_ = out.Close()
			return err
		}
	}
}
