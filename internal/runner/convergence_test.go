package runner_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

func TestOldJobResponseCannotUndoAssignment(t *testing.T) {
	host := newPlatform()
	ctl := controller(t, configuration(t), host)
	ctl.send(t, event(host.job(1, "queued")))
	host.wait(t, "registered runner", func() bool { return len(host.started) == 1 })

	requested, respond := make(chan struct{}), make(chan struct{})
	signal := sync.OnceFunc(func() { close(requested) })
	host.mu.Lock()
	host.delayJob = func(ctx context.Context, job runner.Job) {
		if job.ID == 1 {
			signal()
			select {
			case <-respond:
			case <-ctx.Done():
			}
		}
	}
	host.mu.Unlock()
	late := event(host.job(2, "queued"))
	host.job(2, "completed")
	ctl.send(t, late)
	select {
	case <-requested:
	case <-time.After(5 * time.Second):
		t.Fatal("no concurrent confirmation")
	}
	assigned := event(host.job(1, "in_progress"))
	assigned.Job.RunnerID = 101
	ctl.send(t, assigned)
	close(respond)
	host.wait(
		t,
		"unneeded second guest discarded",
		func() bool { return host.boots == 2 && len(host.guests) == 1 },
	)
	ctl.stop()
	if len(host.issued) != 1 {
		t.Fatalf("reopened job 1 and issued %v", host.issued)
	}
}

// Simulate deliveries committed before a previous process could reconcile.
func pending(t *testing.T, cfg config.Config, host *platform, deliveries ...runner.Delivery) {
	t.Helper()
	ctl, err := runner.Open(cfg, host, runner.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ctl.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, delivery := range deliveries {
		if err = ctl.Receive(t.Context(), delivery); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUnreachableJobDoesNotBlockOtherWork(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	host.missingJob = 1
	pending(t, cfg, host, event(host.job(1, "queued")), event(host.job(2, "queued")))
	ctl := controller(t, cfg, host)
	host.wait(t, "independent registration", func() bool { return len(host.started) == 1 })
	host.mu.Lock()
	host.listing = true
	host.missingJob = 0
	host.mu.Unlock()
	ctl.RescanWebhooks()
	host.wait(t, "reappearing job", func() bool { return len(host.started) == 2 })
	ctl.stop()
	if host.boots != 2 {
		t.Fatalf("booted %d guests for two jobs", host.boots)
	}
}

func TestTerminalEventWithoutLabelsSurvivesRestart(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	first := event(host.job(5, "queued"))
	done := event(host.job(5, "completed"))
	done.Job.Labels = nil
	replay := first
	replay.ID = "late"
	host.job(5, "queued")
	pending(t, cfg, host, first, done, replay, event(host.job(7, "queued")))
	ctl := controller(t, cfg, host)
	host.wait(t, "independent guest", func() bool { return host.checks >= 2 })
	ctl.stop()
	if host.boots != 1 || len(host.issued) != 1 {
		t.Fatalf("replayed a completed job: %v", host.issued)
	}
}

func TestDisconnectInterruptsGuestHandshake(t *testing.T) {
	cfg := configuration(t)
	cfg.Pools[0].Source = config.ScaleSetSource
	host := newPlatform()
	host.handshaking = true
	ctl := controller(t, cfg, host)
	host.wait(t, "listener", func() bool {
		id, err := ctl.LoadSet(t.Context(), "build")
		return err == nil && id != 0
	})
	online := runner.ScaleSnapshot{Online: true, Assigned: 1}
	if err := ctl.UpdateScale(t.Context(), "build", online); err != nil {
		t.Fatal(err)
	}
	host.wait(
		t,
		"active handshake",
		func() bool { return len(host.issued) == 1 && host.checks > 0 },
	)
	if err := ctl.UpdateScale(t.Context(), "build", runner.ScaleSnapshot{}); err != nil {
		t.Fatal(err)
	}
	host.wait(t, "cancelled handshake", func() bool { return host.canceledHandshake })
	if err := ctl.UpdateScale(t.Context(), "build", online); err != nil {
		t.Fatal(err)
	}
	host.wait(t, "fresh handoff", func() bool { return len(host.started) == 1 })
	ctl.stop()
	if len(host.issued) != 2 || host.issued[1] != "fc-"+host.started[0].ID {
		t.Fatalf("replayed stale session: %v", host.issued)
	}
}

func TestFailedTAPDoesNotDiscardHealthyGuests(t *testing.T) {
	host := newPlatform()
	host.badTAP = true
	host.listing = true
	host.job(1, "queued")
	host.job(2, "queued")
	ctl := controller(t, configuration(t), host)
	host.wait(t, "registration on working TAP", func() bool { return len(host.started) > 0 })
	ctl.stop()
	if len(host.issued) != 1 || host.started[0].Slot != 1 {
		t.Fatalf("unexpected guests: %v", host.started)
	}
}
