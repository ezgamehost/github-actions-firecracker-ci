package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

func TestRoutingAndReplay(t *testing.T) {
	host := newPlatform()
	ctl := controller(t, configuration(t), host)
	host.wait(t, "startup discovery", func() bool { return host.scans > 0 })
	rejected := event(host.job(1, "queued"))
	rejected.Hook = "unrelated"
	ctl.send(t, rejected)
	rejected = event(host.job(2, "queued"))
	rejected.InstallationID++
	ctl.send(t, rejected)
	rejected = event(host.job(3, "queued"))
	rejected.OwnerID++
	ctl.send(t, rejected)
	rejected = event(host.job(4, "queued"))
	rejected.Job.RepositoryID++
	ctl.send(t, rejected)
	rejected = event(host.job(5, "queued"))
	rejected.Job.Labels = []string{"build", "unknown"}
	ctl.send(t, rejected)
	ctl.send(t, event(host.job(6, "completed")))
	ctl.send(t, event(host.job(6, "queued")))
	ctl.send(t, event(host.job(7, "waiting")))

	queued := event(host.job(8, "queued"))
	ctl.send(t, queued)
	ctl.send(t, queued)
	queued.ID = "different-delivery"
	ctl.send(t, queued)
	host.wait(t, "one registration", func() bool { return host.checks > 1 })
	ctl.stop()
	if host.boots != 1 || len(host.started) != 1 {
		t.Fatalf("boots=%d starts=%d", host.boots, len(host.started))
	}
}

func TestRunnerBelongsToItsAssignedJob(t *testing.T) {
	host := newPlatform()
	cfg := configuration(t)
	ctl := controller(t, cfg, host)
	ctl.send(t, event(host.job(1, "queued")))
	host.wait(t, "first runner", func() bool { return len(host.started) == 1 })
	other := event(host.job(2, "in_progress"))
	other.Job.RunnerID = 101
	other.Job.Labels = []string{"linux"}
	ctl.send(t, other)
	host.wait(t, "replacement for still queued job", func() bool { return len(host.started) == 2 })
	ctl.send(t, event(host.job(1, "completed")))
	host.wait(t, "surplus retired", func() bool { return len(host.removed) == 1 })
	ctl.stop()
	if !slices.Equal(host.removed, []int64{102}) || host.guests[host.started[0]] != runner.Running {
		t.Fatalf("retired wrong runner: %v", host.removed)
	}
	host.guests[host.started[0]] = runner.Exited
	ctl = controller(t, cfg, host)
	other.Job.Status = "completed"
	other.ID = "actual-completion"
	ctl.send(t, other)
	host.wait(t, "post-exit cleanup", func() bool { return len(host.removed) == 2 })
}

func TestConcurrentDemandCancelledDuringBoot(t *testing.T) {
	host := newPlatform()
	gate := make(chan struct{})
	host.launchGate = gate
	host.listing = true
	for id := range int64(12) {
		host.job(id+1, "queued")
	}
	ctl := controller(t, configuration(t), host)
	var senders errgroup.Group
	for id := range int64(12) {
		delivery := event(host.job(id+1, "queued"))
		senders.Go(func() error { return ctl.Receive(t.Context(), delivery) })
	}
	if err := senders.Wait(); err != nil {
		t.Fatal(err)
	}
	host.wait(t, "pool at cap", func() bool { return host.peak == 2 })
	for id := range int64(12) {
		ctl.send(t, event(host.job(id+1, "completed")))
	}
	close(gate)
	host.wait(t, "cancelled guests discarded", func() bool { return len(host.guests) == 0 })
	ctl.stop()
	if host.peak > 2 || len(host.issued) != 0 {
		t.Fatalf("peak=%d issued=%d", host.peak, len(host.issued))
	}
}

func TestRecoverLostRegistrationResponse(t *testing.T) {
	host := newPlatform()
	host.loseRegistration = true
	cfg := configuration(t)
	ctl := controller(t, cfg, host)
	ctl.send(t, event(host.job(17, "queued")))
	host.wait(t, "unacknowledged registration", func() bool { return len(host.issued) == 1 })
	ctl.stop()

	resumed := controller(t, cfg, host)
	host.wait(t, "fresh JIT after orphan recovery", func() bool { return len(host.started) == 1 })
	resumed.stop()
	if len(host.issued) != 2 || host.issued[0] == host.issued[1] ||
		!slices.Equal(host.removed, []int64{101}) {
		t.Fatalf("issued %v, removed %v", host.issued, host.removed)
	}
}

func TestRestartKeepsGuestAfterLostReceipt(t *testing.T) {
	host := newPlatform()
	host.loseReceipt = true
	cfg := configuration(t)
	first := controller(t, cfg, host)
	first.send(t, event(host.job(43, "queued")))
	host.wait(t, "guest start", func() bool { return len(host.started) == 1 })
	first.stop()

	second := controller(t, cfg, host)
	host.wait(t, "startup ownership check", func() bool { return host.checks >= 2 })
	second.stop()
	if host.boots != 1 || len(host.issued) != 1 || len(host.removed) != 0 {
		t.Fatalf(
			"duplicate launch after lost receipt: boots=%d, issued=%v",
			host.boots,
			host.issued,
		)
	}
}

func TestRecoveryScanAndBusyGuest(t *testing.T) {
	host := newPlatform()
	host.refuseStop = true
	ctl := controller(t, configuration(t), host)
	host.wait(t, "first scan", func() bool { return host.scans > 0 })
	host.job(18, "queued")
	host.mu.Lock()
	host.listing = true
	host.mu.Unlock()
	ctl.RescanWebhooks()
	host.wait(t, "missed webhook recovered", func() bool { return len(host.started) == 1 })
	host.job(18, "completed")
	host.mu.Lock()
	host.listing = false
	host.mu.Unlock()
	ctl.RescanWebhooks()
	host.wait(t, "guest refused idle stop", func() bool { return host.stopped > 0 })
	ctl.stop()
	if len(host.guests) != 1 || len(host.removed) != 0 {
		t.Fatal("discarded a busy guest")
	}
}

func TestScaleSetSnapshotsAndOwnership(t *testing.T) {
	cfg := configuration(t)
	spec := &cfg.Pools[0]
	spec.Source = config.ScaleSetSource
	spec.Hook = ""
	spec.Labels = nil
	spec.RepositoryIDs = nil
	host := newPlatform()
	ctl := controller(t, cfg, host)
	ctx := t.Context()
	host.wait(t, "listener ownership", func() bool {
		id, err := ctl.LoadSet(ctx, "build")
		return err == nil && id == 41
	})
	for _, id := range []int64{0, 42} {
		if err := ctl.SaveSet(ctx, "build", id); err == nil {
			t.Fatalf("accepted replacement %d", id)
		}
	}
	snapshot := runner.ScaleSnapshot{Online: true, Assigned: 2}
	for range 3 {
		if err := ctl.UpdateScale(ctx, "build", snapshot); err != nil {
			t.Fatal(err)
		}
	}
	host.wait(t, "two assigned runners", func() bool { return len(host.started) == 2 })
	snapshot.Started = []runner.Assignment{{RunnerID: 101, RequestID: 12}}
	snapshot.Assigned = 1
	if err := ctl.UpdateScale(ctx, "build", snapshot); err != nil {
		t.Fatal(err)
	}
	host.wait(t, "retired only surplus", func() bool { return len(host.removed) == 1 })
	snapshot.Completed = snapshot.Started
	snapshot.Assigned = 0
	if err := ctl.UpdateScale(ctx, "build", snapshot); err != nil {
		t.Fatal(err)
	}
	if err := ctl.UpdateScale(ctx, "missing", snapshot); err == nil {
		t.Fatal("accepted an unknown pool")
	}
	ctl.stop()
	if host.removed[0] != 102 || host.boots != 2 {
		t.Fatalf("removed %v, boots %d", host.removed, host.boots)
	}
}

func TestDurableStateRequiresExclusiveOwnership(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	first := controller(t, cfg, host)
	reject := func() {
		t.Helper()
		other, err := runner.Open(cfg, host, runner.Options{})
		if err == nil {
			_ = other.Close()
			t.Fatal("accepted conflicting controller")
		}
	}
	reject()
	first.send(t, event(host.job(1, "queued")))
	host.wait(t, "runner to protect", func() bool { return len(host.started) == 1 })
	first.stop()
	if err := first.Receive(t.Context(), event(host.job(2, "queued"))); err == nil {
		t.Fatal("acknowledged an event after closing storage")
	}
	cfg.Pools[0].RunnerGroupID++
	reject()
	cfg.Pools[0].RunnerGroupID--
	cfg.Firecracker.Taps[0] = "different"
	reject()
}

func TestBadStateAndMissingBackend(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	if err := os.Mkdir(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.StateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if ctl, err := runner.Open(cfg, host, runner.Options{}); err == nil {
		_ = ctl.Close()
		t.Fatal("permitted a shared state directory")
	}
	cfg.StateDir = filepath.Join(cfg.StateDir, "private")
	ctl, err := runner.Open(cfg, host, runner.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = ctl.Run(t.Context(), nil); err == nil {
		t.Fatal("missing backend was accepted")
	}
	if err = ctl.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoveryFailureRecoversWithoutDroppingDemand(t *testing.T) {
	host := newPlatform()
	host.offline = true
	cfg := configuration(t)
	ctl := controller(t, cfg, host)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	if err := ctl.Receive(ctx, event(host.job(9, "queued"))); err != nil {
		t.Fatal(err)
	}
	host.wait(t, "failed scan", func() bool { return host.scans > 0 })
	host.mu.Lock()
	host.offline = false
	host.mu.Unlock()
	host.wait(t, "verified retry", func() bool { return len(host.started) == 1 })
}
