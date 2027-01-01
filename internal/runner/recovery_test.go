package runner_test

import (
	"slices"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

func TestCompletedJobCannotBorrowExistingDemand(t *testing.T) {
	host := newPlatform()
	ctl := controller(t, configuration(t), host)
	ctl.send(t, event(host.job(1, "queued")))
	host.wait(t, "runner covering job 1", func() bool { return len(host.started) == 1 })
	late := event(host.job(2, "queued"))
	host.job(2, "completed")
	ctl.send(t, late)
	host.wait(
		t,
		"stale job rechecked",
		func() bool { return host.boots == 2 && len(host.guests) == 1 },
	)
	ctl.stop()
	if len(host.issued) != 1 {
		t.Fatalf("issued an additional registration: %v", host.issued)
	}
}

func TestDisconnectInvalidatesJITInFlight(t *testing.T) {
	cfg := configuration(t)
	cfg.Pools[0].Source = config.ScaleSetSource
	cfg.Pools[0].Hook = ""
	host := newPlatform()
	gate := make(chan struct{})
	host.requestGate = gate
	ctl := controller(t, cfg, host)
	host.wait(t, "open session", func() bool {
		id, err := ctl.LoadSet(t.Context(), "build")
		return err == nil && id != 0
	})
	update := func(online bool) {
		t.Helper()
		snapshot := runner.ScaleSnapshot{Online: online, Assigned: 1}
		if err := ctl.UpdateScale(t.Context(), "build", snapshot); err != nil {
			t.Fatal(err)
		}
	}
	update(true)
	host.wait(t, "in-flight request", func() bool { return len(host.issued) == 1 })
	update(false)
	update(true)
	close(gate)
	host.wait(
		t,
		"replacement in new session",
		func() bool { return len(host.issued) == 2 && len(host.started) == 1 },
	)
	ctl.stop()
	if !slices.Equal(host.removed, []int64{101}) || "fc-"+host.started[0].ID != host.issued[1] {
		t.Fatal("delivered a registration from the wrong session")
	}
}

func TestDelayedRegistrationVisibilityAfterTimeout(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	host.loseRegistration = true
	host.hideResponses = 1
	gate := make(chan struct{})
	host.requestGate = gate
	first := controller(t, cfg, host)
	first.send(t, event(host.job(1, "queued")))
	host.wait(t, "in-flight registration", func() bool { return len(host.issued) == 1 })
	// The request itself outlasts the configured visibility grace period.
	<-time.After(55 * time.Millisecond)
	close(gate)
	host.wait(t, "failed registration cleanup", func() bool { return len(host.guests) == 0 })
	first.stop()
	second := controller(t, cfg, host)
	host.wait(t, "runner after orphan recovery", func() bool { return len(host.started) > 0 })
	second.stop()
	if !slices.Equal(host.removed, []int64{101}) || len(host.remote) != 1 {
		t.Fatalf(
			"lost track of a timed out request: removed=%v remaining=%v",
			host.removed,
			host.remote,
		)
	}
}

func TestControllerRestartVerifiesLiveRunner(t *testing.T) {
	scenarios := []string{"absent", "busy", "active worker", "mismatched id", "mismatched name"}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			cfg := configuration(t)
			host := newPlatform()
			first := controller(t, cfg, host)
			first.send(t, event(host.job(42, "queued")))
			host.wait(t, "guest ready", func() bool { return len(host.started) == 1 })
			first.stop()
			name := host.issued[0]
			switch scenario {
			case "absent", "active worker":
				delete(host.remote, name)
				host.refuseStop = scenario == "active worker"
			case "busy":
				host.remote[name] = runner.Remote{Name: name, ID: 101, Busy: true}
			case "mismatched id":
				host.remote[name] = runner.Remote{Name: name, ID: 999}
			case "mismatched name":
				host.remote[name] = runner.Remote{Name: "unowned", ID: 101}
			}
			lookups := host.lookups
			second := controller(t, cfg, host)
			if scenario == "mismatched id" || scenario == "mismatched name" {
				host.wait(t, "remote identity check", func() bool { return host.lookups > lookups })
			} else {
				host.wait(
					t,
					"replacement for queued job",
					func() bool { return len(host.started) == 2 },
				)
			}
			second.stop()
			if len(host.removed) != 0 {
				t.Fatalf("deleted unowned or busy registration: %v", host.removed)
			}
			_, exists := host.guests[host.started[0]]
			if exists != (scenario != "absent") {
				t.Fatalf("unexpected guest retention after %s: %v", scenario, exists)
			}
		})
	}
}

func TestOutageAllowsLocalCleanupAndDefersDeregistration(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	first := controller(t, cfg, host)
	first.send(t, event(host.job(33, "queued")))
	host.wait(t, "guest ready", func() bool { return len(host.started) == 1 })
	first.stop()
	host.offline = true
	host.guests[host.started[0]] = runner.Exited
	second := controller(t, cfg, host)
	host.wait(t, "local disk removal", func() bool { return len(host.guests) == 0 })
	second.stop()
	if len(host.remote) != 1 {
		t.Fatal("acted on remote state while disconnected")
	}
	host.offline = false
	host.job(33, "completed")
	controller(t, cfg, host)
	host.wait(t, "verified remote cleanup", func() bool { return len(host.remote) == 0 })
}

func TestBusyRemoteSurvivesGuestExit(t *testing.T) {
	cfg := configuration(t)
	host := newPlatform()
	first := controller(t, cfg, host)
	first.send(t, event(host.job(29, "queued")))
	host.wait(t, "started", func() bool { return len(host.started) == 1 })
	first.stop()
	name := host.issued[0]
	host.guests[host.started[0]] = runner.Exited
	host.remote[name] = runner.Remote{ID: 101, Name: name, Busy: true}
	host.job(29, "completed")
	previous := host.lookups
	second := controller(t, cfg, host)
	host.wait(t, "refused removal", func() bool { return host.lookups > previous })
	second.stop()
	if len(host.remote) != 1 || len(host.guests) != 0 {
		t.Fatalf("cleanup with busy remote: guests=%v remote=%v", host.guests, host.remote)
	}
	host.remote[name] = runner.Remote{ID: 101, Name: name}
	controller(t, cfg, host)
	host.wait(t, "eventual cleanup", func() bool { return len(host.removed) == 1 })
}
