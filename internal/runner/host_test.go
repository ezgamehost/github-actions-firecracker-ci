package runner_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

// The external world outlives individual controller processes. Every scenario
// uses the controller's public event surface and a real on-disk database.
type platform struct {
	delayJob          func(context.Context, runner.Job)
	missingJob        int64
	badTAP            bool
	handshaking       bool
	canceledHandshake bool
	mu                sync.Mutex
	jobs              map[int64]runner.Job
	listing           bool
	guests            map[runner.VM]runner.VMStatus
	remote            map[string]runner.Remote
	issued            []string
	removed           []int64
	started           []runner.VM
	boots             int
	checks            int
	scans             int
	stopped           int
	peak              int
	launchGate        <-chan struct{}
	requestGate       <-chan struct{}
	lookups           int
	hideResponses     int
	loseRegistration  bool
	loseReceipt       bool
	refuseStop        bool
	offline           bool
}

func newPlatform() *platform {
	return &platform{
		jobs: make(map[int64]runner.Job), guests: make(map[runner.VM]runner.VMStatus),
		remote: make(map[string]runner.Remote),
	}
}

func (s *platform) Resolve(context.Context, config.Pool) ([]runner.Repository, error) {
	return []runner.Repository{{ID: 10, OwnerID: 20, Name: "org/project"}}, nil
}

func (s *platform) Scan(context.Context, runner.Repository) ([]runner.Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scans++
	if s.offline {
		return nil, errors.New("discovery temporarily unavailable")
	}
	if !s.listing {
		return nil, nil
	}
	return slices.Collect(maps.Values(s.jobs)), nil
}

func (s *platform) Job(ctx context.Context, _ runner.Repository, id int64) (runner.Job, error) {
	s.mu.Lock()
	job, ok := s.jobs[id]
	delay, missing := s.delayJob, s.missingJob
	s.mu.Unlock()
	if id == missing {
		return runner.Job{}, runner.ErrJobUnavailable
	}
	if delay != nil {
		delay(ctx, job)
	}
	if !ok {
		return runner.Job{}, fmt.Errorf("unrecognized job %d", id)
	}
	return job, nil
}

func (s *platform) Register(ctx context.Context, name string) (runner.Registration, error) {
	s.mu.Lock()
	s.issued = append(s.issued, name)
	id := int64(100 + len(s.issued))
	s.remote[name] = runner.Remote{ID: id, Name: name}
	lost, gate := s.loseRegistration, s.requestGate
	s.loseRegistration = false
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return runner.Registration{}, ctx.Err()
		}
	}
	if lost {
		return runner.Registration{}, io.ErrUnexpectedEOF
	}
	return runner.Registration{ID: id, Encoded: "jit-" + name}, nil
}

func (s *platform) Find(_ context.Context, name string) (runner.Remote, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lookups++
	if s.hideResponses > 0 {
		s.hideResponses--
		return runner.Remote{}, nil
	}
	return s.remote[name], nil
}

func (s *platform) Remove(_ context.Context, id int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, remote := range s.remote {
		if remote.ID != id {
			continue
		}
		for vm := range s.guests {
			if "fc-"+vm.ID == name {
				return errors.New("remote deletion before local cleanup")
			}
		}
		delete(s.remote, name)
		s.removed = append(s.removed, id)
		return nil
	}
	return fmt.Errorf("unknown runner %d", id)
}

func (s *platform) Boot(ctx context.Context, vm runner.VM) error {
	s.mu.Lock()
	if s.badTAP && vm.Slot == 0 {
		s.mu.Unlock()
		return errors.New("TAP unavailable")
	}
	for other := range s.guests {
		if other.Slot == vm.Slot {
			s.mu.Unlock()
			return errors.New("concurrent TAP assignment")
		}
	}
	s.guests[vm] = runner.Ready
	s.boots++
	s.peak = max(s.peak, len(s.guests))
	gate := s.launchGate
	s.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (s *platform) Start(ctx context.Context, vm runner.VM, encoded string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handshaking && !s.canceledHandshake {
		s.checks++
		s.mu.Unlock()
		<-ctx.Done()
		s.mu.Lock()
		s.canceledHandshake = true
		return ctx.Err()
	}
	if s.guests[vm] != runner.Ready || encoded != "jit-fc-"+vm.ID {
		return errors.New("registration did not belong to this fresh guest")
	}
	s.guests[vm] = runner.Running
	s.started = append(s.started, vm)
	if s.loseReceipt {
		s.loseReceipt = false
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (s *platform) Inspect(_ context.Context, vm runner.VM) (runner.VMStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks++
	if status, ok := s.guests[vm]; ok {
		return status, nil
	}
	return runner.Missing, nil
}

func (s *platform) StopIdle(_ context.Context, vm runner.VM) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped++
	if s.refuseStop {
		return false, nil
	}
	s.guests[vm] = runner.Exited
	return true, nil
}

func (s *platform) Cleanup(_ context.Context, vm runner.VM) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guests[vm] == runner.Running {
		return errors.New("cannot discard running guest")
	}
	delete(s.guests, vm)
	return nil
}

func (s *platform) job(id int64, status string) runner.Job {
	job := runner.Job{
		ID: id, RunID: 1, RunAttempt: 1, RepositoryID: 10, Status: status,
		Labels: []string{"LINUX", "build"},
	}
	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()
	return job
}

func (s *platform) wait(t *testing.T, description string, ready func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		ok := ready()
		s.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for %s", description)
		case <-tick.C:
		}
	}
}

func configuration(t *testing.T) config.Config {
	return config.Config{
		StateDir: filepath.Join(t.TempDir(), "state"), HostMaxRunners: 2,
		Firecracker: config.Firecracker{Taps: []string{"tap0", "tap1"}},
		Credentials: map[string]config.Credential{"ci": {App: &config.App{InstallationID: 12}}},
		Pools: []config.Pool{{
			Name: "build", Source: config.WebhookSource, Credential: "ci", Hook: "events",
			Organization: &config.Organization{Name: "org", ID: 20}, RepositoryIDs: []int64{10},
			Labels: []string{"linux", "build"}, MaxRunners: 2, RunnerGroupID: 2,
		}},
	}
}

type instance struct {
	*runner.Controller
	stop func()
}

func controller(t *testing.T, cfg config.Config, host *platform) *instance {
	t.Helper()
	options := runner.Options{
		Logger: slog.New(slog.DiscardHandler), SweepInterval: 10 * time.Millisecond,
		IdleTimeout: 20 * time.Millisecond, RegistrationGrace: 40 * time.Millisecond,
	}
	ctl, err := runner.Open(cfg, host, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	backend := runner.Backend{API: host, Registrar: host}
	if cfg.Pools[0].Source == config.ScaleSetSource {
		backend.Listen = func(ctx context.Context) error {
			if err := ctl.SaveSet(ctx, "build", 41); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		}
	}
	go func() { done <- ctl.Run(ctx, map[string]runner.Backend{"build": backend}) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("controller did not stop")
		}
		if err := ctl.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return &instance{Controller: ctl, stop: stop}
}

func event(job runner.Job) runner.Delivery {
	return runner.Delivery{
		Hook: "events", InstallationID: 12, OwnerID: 20, Job: job,
		ID: strings.Join([]string{fmt.Sprint(job.ID), job.Status}, "-"),
	}
}

func (c *instance) send(t *testing.T, d runner.Delivery) {
	t.Helper()
	if err := c.Receive(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}
