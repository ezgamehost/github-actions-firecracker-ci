package scaleset_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

func TestRunnerRegistrationAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		registration, err := host.set.Register(t.Context(), "vm-1")
		if err != nil || registration.ID != 23 || registration.Encoded != "one-time" {
			t.Fatalf("unexpected JIT result, id=%d err=%v", registration.ID, err)
		}
		host.github.remote = agent
		found, err := host.set.Find(t.Context(), "vm-1")
		if err != nil || found.ID != registration.ID || found.Name != "vm-1" {
			t.Fatalf("could not recover the reserved runner: %+v, %v", found, err)
		}
		if err := host.set.Remove(t.Context(), found.ID); err != nil || host.github.removals != 1 {
			t.Fatalf("expected one removal: %v", err)
		}
		host.github.remote = ""
		found, err = host.set.Find(t.Context(), "vm-1")
		if err != nil || found != (runner.Remote{}) {
			t.Fatalf("found retired runner: %+v, %v", found, err)
		}
	})
}

func TestUncertainRegistrationIsNotRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()

		for index, failure := range []response{
			{503, `{"message":"secret"}`},
			{307, `{"message":"secret"}`},
			{401, `{"message":"secret"}`},
			{409, `{"message":"secret"}`},
			{404, `{"message":"secret"}`},
			{200, `{"encodedJITConfig":"secret"}`},
		} {
			host.github.jit = failure
			data, err := host.set.Register(t.Context(), "vm-1")
			if err == nil || strings.Contains(err.Error(), "secret") || data.Encoded != "" {
				t.Errorf("untrusted response with HTTP %d was accepted or leaked", failure.status)
			}
			if host.github.jitRequests != index+1 {
				t.Fatal("JIT creation was replayed")
			}
		}
	})
}

func TestCrossPoolCleanupIsBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		host.github.remote = `{"id":23,"name":"vm-1","runnerScaleSetId":43}`
		if _, err := host.set.Find(t.Context(), "vm-1"); err == nil {
			t.Error("matched runner belonging to a different set")
		}
		if err := host.set.Remove(t.Context(), 23); err == nil || host.github.removals != 0 {
			t.Fatal("deleted a runner belonging to a different set")
		}
		host.github.remote = agent
		host.github.deleteStatus = 409
		if err := host.set.Remove(t.Context(), 23); err == nil {
			t.Error("treated busy runner as removed")
		}
	})
}

func TestSetOwnershipSurvivesRestart(t *testing.T) {
	tests := []struct {
		name   string
		stored int64
		server string
	}{
		{"unowned set", 0, owned},
		{"set ID replaced", 9, owned},
		{"owned set missing", 12, ""},
		{"runner group changed", 12, strings.Replace(owned, "7", "8", 1)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			host := newDeployment(t, false)
			host.state.id = test.stored
			host.github.set = test.server
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := host.set.Run(ctx, host.state); err == nil {
				t.Fatal("unexpected adoption of a conflicting set")
			}
			if host.github.creates != 0 || host.github.sessions != 0 {
				t.Fatal("mutated GitHub before confirming ownership")
			}
		})
	}
}

func TestLookupFailuresLeaveTheReservationIntact(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		host.github.faults.Store("GET "+agents, true)
		if _, err := host.set.Find(t.Context(), "vm-1"); err == nil {
			t.Fatal("reported an uncertain runner as absent")
		}
		host.github.faults.Store("GET "+agents+"/23", true)
		if err := host.set.Remove(t.Context(), 23); err == nil || host.github.removals != 0 {
			t.Fatal("removed a runner after failed ownership verification")
		}
	})
}
