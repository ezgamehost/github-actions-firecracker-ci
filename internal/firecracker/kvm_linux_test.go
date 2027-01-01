package firecracker_test

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/firecracker"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

// TestKVMGuest boots an operator-supplied image on a dedicated, unused TAP.
// It reads only the YAML and local VM inputs. No GitHub credential is needed.
func TestKVMGuest(t *testing.T) {
	path := os.Getenv("FIRECRACKER_CI_KVM_CONFIG")
	if path == "" {
		t.Skip("set FIRECRACKER_CI_KVM_CONFIG to a dedicated smoke-test YAML file")
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(cfg.StateDir, "smoke-")
	if err != nil {
		t.Fatal(err)
	}
	host, err := firecracker.New(cfg.Firecracker, dir)
	if err != nil {
		t.Fatal(err)
	}
	vm := runner.VM{ID: strings.ToLower(rand.Text()), Slot: 0}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := host.Cleanup(ctx, vm); err != nil {
			t.Errorf("cleanup failed, inspect %s: %v", dir, err)
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if err := host.Boot(t.Context(), vm); err != nil {
		t.Fatal(err)
	}
	expectStatus(t, host, vm, runner.Ready)
	if stopped, err := host.StopIdle(t.Context(), vm); err != nil || !stopped {
		t.Fatalf("guest shutdown = %v (%v)", stopped, err)
	}
	expectStatus(t, host, vm, runner.Exited)
}
