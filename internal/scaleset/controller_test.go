package scaleset_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
	controller "github.com/ezgamehost/github-actions-firecracker-ci/internal/service"
)

// A running VM survives a controller restart. Each guest accepts only the
// configuration generated for its own reservation.
type guests struct {
	starts chan runner.VM
}

func (g *guests) Boot(context.Context, runner.VM) error { return nil }

func (g *guests) Start(_ context.Context, vm runner.VM, encoded string) error {
	if encoded != "jit-fc-"+vm.ID {
		return errors.New("wrong guest received the JIT configuration")
	}
	g.starts <- vm
	return nil
}

func (g *guests) Inspect(context.Context, runner.VM) (runner.VMStatus, error) {
	return runner.Running, nil
}

func (g *guests) StopIdle(context.Context, runner.VM) (bool, error) {
	return false, errors.New("expected both guests to stay busy")
}

func (g *guests) Cleanup(context.Context, runner.VM) error {
	return errors.New("attempted to destroy a busy guest")
}

func TestControllerRestartsWithExistingSetAndBusyGuest(t *testing.T) {
	host := newDeployment(t, false)
	github := host.github
	var registrations atomic.Int64
	var runners sync.Map
	github.mux.HandleFunc("GET tenant.actions.githubusercontent.com"+agents,
		func(w http.ResponseWriter, r *http.Request) {
			name := r.URL.Query().Get("agentName")
			id, ok := runners.Load(name)
			if !ok {
				t.Error("looked up a runner without a registration")
			}
			writeList(w, fmt.Sprintf(`{"id":%d,"name":%q,"runnerScaleSetId":12}`, id, name))
		})
	github.mux.HandleFunc("POST tenant.actions.githubusercontent.com"+sets+"/12/generatejitconfig",
		func(w http.ResponseWriter, r *http.Request) {
			github.authorize(r, "Bearer "+admin)
			var body struct{ Name string }
			if json.NewDecoder(r.Body).Decode(&body) != nil {
				t.Error("invalid JIT request")
			}
			id := registrations.Add(1)
			runners.Store(body.Name, id)
			_, _ = fmt.Fprintf(w, `{
				"runner":{"id":%d,"name":%q,"runnerScaleSetId":12},
				"encodedJITConfig":%q
			}`, id, body.Name, "jit-"+body.Name)
		})
	cfg := config.Config{
		Version:        1,
		StateDir:       filepath.Join(t.TempDir(), "state"),
		HostMaxRunners: 4,
		Firecracker:    config.Firecracker{Taps: []string{"tap0", "tap1", "tap2", "tap3"}},
		Credentials:    map[string]config.Credential{"builds": {PATFile: host.secret}},
		Pools: []config.Pool{{
			Name: "fc-release", Source: config.ScaleSetSource, Credential: "builds",
			Organization:  &config.Organization{Name: github.scope, ID: 34},
			RunnerGroupID: 7, MaxRunners: 4,
		}},
	}
	machines := &guests{starts: make(chan runner.VM, 4)}
	first := machines.runUntilStart(t, cfg, github)
	github.queue <- response{200, `{
		"messageId":20,"messageType":"RunnerScaleSetJobMessages",
		"statistics":{"totalAssignedJobs":2,"totalRunningJobs":1}
	}`}
	second := machines.runUntilStart(t, cfg, github)
	if first.ID == second.ID || first.Slot == second.Slot {
		t.Fatal("second job reused the first guest or its network device")
	}
	if github.creates != 1 || github.sessions != 2 || registrations.Load() != 2 {
		t.Fatalf("created %d sets, %d sessions and %d runners",
			github.creates, github.sessions, registrations.Load())
	}
}

func (g *guests) runUntilStart(t *testing.T, cfg config.Config, github *service) runner.VM {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- controller.Run(ctx, cfg, controller.Options{
			GitHub: &http.Client{Transport: github}, Host: g,
		})
	}()
	select {
	case vm := <-g.starts:
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return vm
	case err := <-done:
		t.Fatalf("controller stopped before starting a guest: %v", err)
	case <-ctx.Done():
		t.Fatalf("timed out waiting for registration: %v", <-done)
	}
	return runner.VM{}
}
