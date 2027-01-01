package scaleset_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/scaleset"
)

type store struct {
	mu             sync.Mutex
	id             int64
	snapshots      []runner.ScaleSnapshot
	failNextWrite  bool
	storageFailure string
}

func (s *store) LoadSet(context.Context, string) (int64, error) {
	if s.storageFailure == "load" {
		return 0, errors.New("cannot read state")
	}
	return s.id, nil
}

func (s *store) SaveSet(_ context.Context, pool string, id int64) error {
	if pool != "fc-release" || s.id != 0 || s.storageFailure == "save" {
		return errors.New("unexpected scale set ownership change")
	}
	s.id = id
	return nil
}

func (s *store) UpdateScale(_ context.Context, pool string, snapshot runner.ScaleSnapshot) error {
	if pool != "fc-release" || s.failNextWrite {
		s.failNextWrite = false
		return errors.New("snapshot not persisted")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshots = append(s.snapshots, snapshot)
	return nil
}

type deployment struct {
	set    *scaleset.Set
	state  *store
	github *service
	secret string
}

func newDeployment(t *testing.T, useApp bool) *deployment {
	t.Helper()
	pool := config.Pool{
		Source: "scale_set", Name: "fc-release", RunnerGroupID: 7, MaxRunners: 4,
	}
	github := &service{
		t: t, mux: http.NewServeMux(), queue: make(chan response, 1),
		scope: "acme", token: "pat", deleteStatus: http.StatusNoContent,
		jit: response{200, `{"runner":` + agent + `,"encodedJITConfig":"one-time"}`},
	}
	secret := filepath.Join(t.TempDir(), "credential")
	cred := config.Credential{PATFile: secret}
	if useApp {
		cred = appCredential(t, secret)
		github.scope = "acme/release"
		github.token = "installation"
		pool.Repository = &config.Repository{Name: github.scope, ID: 56, OwnerID: 34}
	} else {
		writeSecret(t, secret, []byte("pat\n"))
		pool.Organization = &config.Organization{Name: github.scope, ID: 34}
	}
	github.authRoutes()
	github.setRoutes()
	github.queueRoutes()
	github.runnerRoutes()

	set, err := scaleset.New(pool, cred, &http.Client{Transport: github})
	if err != nil {
		t.Fatal(err)
	}
	return &deployment{set: set, state: &store{}, github: github, secret: secret}
}

func appCredential(t *testing.T, path string) config.Credential {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	writeSecret(t, path, pem.EncodeToMemory(&pem.Block{
		Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key),
	}))
	return config.Credential{App: &config.App{
		ClientID: "Iv1.app", InstallationID: 42, PrivateKeyFile: path,
	}}
}

func writeSecret(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func (d *deployment) start(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() {
		stopped <- d.set.Run(ctx, d.state)
	}()
	synctest.Wait()
	return func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("session shutdown: %v", err)
		}
	}
}

func (d *deployment) deliver(response response) {
	d.github.queue <- response
	synctest.Wait()
}

func (d *deployment) checkLatest(t *testing.T, want runner.ScaleSnapshot) {
	t.Helper()
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	snapshots := d.state.snapshots
	if len(snapshots) == 0 || !reflect.DeepEqual(snapshots[len(snapshots)-1], want) {
		t.Fatalf("expected latest snapshot %+v, got %+v", want, snapshots)
	}
}

func batch() response {
	jobs := `[{"messageType":"JobAvailable","runnerRequestId":81},
		{"messageType":"JobAvailable","runnerRequestId":82},
		{"messageType":"JobStarted","runnerRequestId":75,"runnerId":23},
		{"messageType":"JobCompleted","runnerRequestId":74,"runnerId":22}]`
	return response{http.StatusOK, fmt.Sprintf(`{
		"messageId":19,"messageType":"RunnerScaleSetJobMessages","body":%q,
		"statistics":{"totalAssignedJobs":3,"totalRunningJobs":1}
	}`, jobs)}
}

func TestSessionLifecycle(t *testing.T) {
	for _, auth := range []string{"PAT at organization", "App at repository"} {
		t.Run(auth, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := newDeployment(t, strings.HasPrefix(auth, "App"))
				host.consumeJobs(t)
				host.checkLatest(t, runner.ScaleSnapshot{})
				restart := host.start(t)
				host.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
				restart()
				if host.github.creates != 1 || host.github.closes != 2 {
					t.Fatal("restart must reuse the set and close both sessions")
				}
			})
		})
	}
}

func (d *deployment) consumeJobs(t *testing.T) {
	t.Helper()
	defer d.start(t)()
	d.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
	if err := d.set.Run(t.Context(), d.state); err == nil {
		t.Fatal("unexpected concurrent session")
	}
	d.deliver(response{202, ""})
	if len(d.state.snapshots) != 1 || d.state.id != 12 {
		t.Fatal("empty poll changed demand or failed to persist ownership")
	}
	d.deliver(batch())
	d.checkLatest(t, runner.ScaleSnapshot{
		Online: true, Assigned: 3,
		Started:   []runner.Assignment{{RunnerID: 23, RequestID: 75}},
		Completed: []runner.Assignment{{RunnerID: 22, RequestID: 74}},
	})
	if !slices.Equal(d.github.acquired, []string{"[81]"}) ||
		!slices.Equal(d.github.acked, []string{"19"}) {
		t.Fatal("did not acquire within capacity and acknowledge")
	}
}

func TestReconnectAndRedelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		host.state.failNextWrite = true
		host.deliver(batch())
		host.checkLatest(t, runner.ScaleSnapshot{})
		if len(host.github.acked) != 0 {
			t.Fatal("acknowledged an uncommitted message")
		}
		if _, err := host.set.Register(t.Context(), "vm-1"); err == nil {
			t.Fatal("registered while disconnected")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		host.deliver(batch())
		if !slices.Equal(host.github.acked, []string{"19"}) {
			t.Fatal("failed to acknowledge redelivery")
		}

		host.deliver(response{429, "{}"})
		time.Sleep(8 * time.Second)
		synctest.Wait()
		host.checkLatest(t, runner.ScaleSnapshot{})
		time.Sleep(time.Second)
		synctest.Wait()
		host.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
	})
}

func TestRotatedCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		writeSecret(t, host.secret, []byte("new-pat"))
		host.github.token = "new-pat"
		if _, err := host.set.Register(t.Context(), "vm-1"); err == nil {
			t.Fatal("used the old credential after rotation")
		}
		host.deliver(response{202, ""})
		host.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
		if host.github.sessions != 2 || host.github.creates != 1 {
			t.Fatal("rotation should reopen the session on the original set")
		}
	})
}

func TestReplacedScopeBlocksReconnect(t *testing.T) {
	for _, scope := range []string{"organization", "repository owner"} {
		t.Run(scope, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := newDeployment(t, scope == "repository owner")
				defer host.start(t)()
				host.github.identity = strings.Replace(
					host.github.identity,
					`"id":34`,
					`"id":35`,
					1,
				)
				if scope == "organization" {
					writeSecret(t, host.secret, []byte("new-pat"))
					host.github.token = "new-pat"
					host.deliver(response{http.StatusAccepted, ""})
				} else {
					host.deliver(response{http.StatusServiceUnavailable, ""})
				}
				time.Sleep(4 * time.Second)
				synctest.Wait()
				host.checkLatest(t, runner.ScaleSnapshot{})
				if host.github.grants != 1 || host.github.sessions != 1 {
					t.Fatal("requested registration access to a replacement scope")
				}
			})
		})
	}
}

func TestUnavailableCredentialSuspendsCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		if err := os.Remove(host.secret); err != nil {
			t.Fatal(err)
		}
		if _, err := host.set.Register(t.Context(), "vm-1"); err == nil {
			t.Error("registered a runner after credential removal")
		}
		host.deliver(response{202, ""})
		time.Sleep(2 * time.Second)
		synctest.Wait()
		host.checkLatest(t, runner.ScaleSnapshot{})
		if _, err := host.set.Find(t.Context(), "vm-1"); err == nil {
			t.Error("unconfirmed registration reported as absent")
		}
		if err := host.set.Remove(t.Context(), 23); err == nil || host.github.removals > 0 {
			t.Error("deleted while offline")
		}
		writeSecret(t, host.secret, []byte("pat"))
		time.Sleep(time.Second)
		synctest.Wait()
		host.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
	})
}

func TestRecoveryAfterServiceFailures(t *testing.T) {
	for _, route := range []string{"GET " + sets, "POST " + sets, "POST " + sets + "/12/sessions"} {
		t.Run(route, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := newDeployment(t, false)
				host.github.faults.Store(route, true)
				defer host.start(t)()
				if _, err := host.set.Register(t.Context(), "vm-1"); err == nil {
					t.Fatal("registration enabled after failed session setup")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				host.checkLatest(t, runner.ScaleSnapshot{Online: true, Assigned: 1})
				if host.github.creates != 1 {
					t.Fatal("recovery duplicated the set")
				}
			})
		})
	}
}

func TestAcquireFailurePreventsAcknowledgement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		host.github.faults.Store("POST "+sets+"/12/acquirejobs", true)
		host.deliver(batch())
		host.checkLatest(t, runner.ScaleSnapshot{})
		if len(host.github.acked) > 0 {
			t.Fatal("acknowledged before acquiring work")
		}
	})
}

func TestStorageFailureCannotAdoptASet(t *testing.T) {
	for _, operation := range []string{"load", "save"} {
		t.Run(operation, func(t *testing.T) {
			host := newDeployment(t, false)
			host.state.storageFailure = operation
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := host.set.Run(ctx, host.state); err == nil {
				t.Fatal("ignored ownership storage failure")
			}
			if host.github.sessions != 0 || host.state.id != 0 {
				t.Fatal("used a scale set without a persisted ID")
			}
			if operation != "save" {
				return
			}
			host.state.storageFailure = ""
			if err := host.set.Run(ctx, host.state); err == nil || host.github.creates > 1 {
				t.Fatal("adopted or recreated unconfirmed set")
			}
		})
	}
}

func TestStaleDemandIsRejectedEvenIfSessionCleanupFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newDeployment(t, false)
		defer host.start(t)()
		time.Sleep(time.Minute)
		host.github.faults.Store("DELETE "+sets+"/12/sessions/"+sessionID, true)
		host.deliver(response{200, `{
			"messageId":20,
			"messageType":"RunnerScaleSetJobMessages",
			"statistics":{"totalAssignedJobs":-1}
		}`})
		host.checkLatest(t, runner.ScaleSnapshot{})
		if len(host.github.acked) != 0 {
			t.Fatal("acknowledged a malformed assignment count")
		}
	})
}
