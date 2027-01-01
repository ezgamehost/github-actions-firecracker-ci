package service_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/firecracker"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/service"
)

func TestWebhookThroughGuestWorker(t *testing.T) {
	for _, auth := range []string{"pat", "app"} {
		t.Run(auth, func(t *testing.T) {
			t.Parallel()
			env := newDeployment(t, config.WebhookSource, auth)
			env.start(t)
			env.wait(t, env.api.scanned)
			env.api.jobs.Store(true)
			env.deliver(t, "tampered", http.StatusUnauthorized)
			env.deliver(t, "delivery-one", http.StatusAccepted)
			env.deliver(t, "delivery-one", http.StatusAccepted)
			env.wait(t, env.api.removed)
			env.verify(t)
		})
	}
}

func TestPollingFindsQueuedJobInActiveRun(t *testing.T) {
	for _, auth := range []string{"app", "pat"} {
		t.Run(auth, func(t *testing.T) {
			t.Parallel()
			env := newDeployment(t, config.PollSource, auth)
			env.start(t)
			env.wait(t, env.api.scanned)
			env.api.jobs.Store(true)
			env.wait(t, env.api.removed)
			env.verify(t)
		})
	}
}

type deployment struct {
	cfg     config.Config
	api     *localAPI
	roots   *x509.CertPool
	address atomic.Value
	log     bytes.Buffer
	done    chan struct{}
	stop    context.CancelFunc
	err     error
}

func newDeployment(t *testing.T, source, auth string) *deployment {
	t.Helper()
	// UNIX sockets have a much shorter path limit than macOS's default temporary path.
	dir, err := os.MkdirTemp("/tmp", "fc-ci-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	api := newAPI(t)
	spec := config.Pool{
		Source: source, Name: "fc-test", Credential: "ci", RunnerGroupID: 1, MaxRunners: 1,
		Labels:     []string{"linux", "fc-test"},
		Repository: &config.Repository{ID: 71, Name: "octo/project", OwnerID: 19},
	}
	cfg := config.Config{
		StateDir:       dir,
		Version:        1,
		HostMaxRunners: 1,
		Credentials:    make(map[string]config.Credential),
		Firecracker: config.Firecracker{
			Binary:    binary,
			Kernel:    filepath.Join(dir, "kernel"),
			RootFS:    write(t, dir, "rootfs", []byte("disk")),
			MemoryMiB: 1024,
			VCPUs:     1,
			BootArgs:  "console=ttyS0",
			Taps:      []string{"tap0"},
		},
	}
	env := &deployment{api: api, roots: x509.NewCertPool(), done: make(chan struct{})}
	if source == config.WebhookSource {
		spec.Hook = "ci"
		cfg.Webhook = env.webhook(t, dir)
	} else {
		spec.PollInterval = time.Second
	}
	if auth == "pat" {
		cfg.Credentials["ci"] = config.Credential{
			PATFile: write(t, dir, "pat", []byte("private-pat")),
		}
	} else {
		cfg.Credentials["ci"] = app(t, dir)
	}
	cfg.Pools = []config.Pool{spec}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	env.cfg, err = config.Load(write(t, dir, "config.yaml", data))
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func write(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func app(t *testing.T, dir string) config.Credential {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	data := pem.EncodeToMemory(
		&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
	)
	return config.Credential{App: &config.App{
		ClientID: "app-client", InstallationID: 45, PrivateKeyFile: write(t, dir, "app.pem", data),
	}}
}

func (d *deployment) webhook(t *testing.T, dir string) *config.Webhook {
	pair := d.api.server.TLS.Certificates[0]
	d.roots.AddCert(d.api.server.Certificate())
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]})
	private, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	return &config.Webhook{
		PublicHost: "example.com",
		Listen:     "127.0.0.1:8443",
		TLS: config.TLS{
			CertFile: write(t, dir, "cert.pem", cert),
			KeyFile:  write(t, dir, "key.pem", key),
		},
		Hooks: map[string]config.Hook{
			"ci": {SecretFile: write(t, dir, "secret", []byte("webhook-key"))},
		},
	}
}

func (d *deployment) start(t *testing.T) {
	t.Helper()
	host, err := firecracker.New(d.cfg.Firecracker, d.cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	d.stop = cancel
	opts := service.Options{
		Host: host, GitHub: &http.Client{Transport: d.api},
		Roots: d.roots, Logger: slog.New(slog.NewTextHandler(&d.log, nil)),
	}
	opts.Listen = func(ctx context.Context, network, _ string) (net.Listener, error) {
		if d.cfg.Webhook == nil {
			return nil, fmt.Errorf("poll host must not listen")
		}
		listener, err := (&net.ListenConfig{}).Listen(ctx, network, "127.0.0.1:0")
		if err == nil {
			d.address.Store(listener.Addr().String())
		}
		return listener, err
	}
	go func() {
		defer close(d.done)
		d.err = service.Run(ctx, d.cfg, opts)
	}()
	t.Cleanup(func() { cancel(); <-d.done })
}

func (d *deployment) wait(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-d.done:
		t.Fatalf("service stopped: %v, %s", d.err, d.log.String())
	case <-time.After(15 * time.Second):
		d.stop()
		<-d.done
		t.Fatalf("service timed out: %v, %s", d.err, d.log.String())
	}
}

func (d *deployment) deliver(t *testing.T, id string, want int) {
	t.Helper()
	installation := ""
	if d.cfg.Credentials["ci"].App != nil {
		installation = `"installation":{"id":45},`
	}
	event := fmt.Sprintf(`{"action":"queued","repository":{"id":71,"owner":{"id":19}},
        %s "workflow_job":%s}`, installation, workflowJob("queued"))
	url := "https://" + d.address.Load().(string) + "/webhooks/github/ci"
	req, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		url,
		strings.NewReader(event),
	)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte("webhook-key"))
	_, _ = io.WriteString(mac, event)
	if id == "tampered" {
		_, _ = io.WriteString(mac, "!")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "workflow_job")
	req.Header.Set("X-GitHub-Delivery", id)
	req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
	resp, err := d.api.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("delivery status %d, want %d", resp.StatusCode, want)
	}
}

func (d *deployment) verify(t *testing.T) {
	t.Helper()
	d.stop()
	<-d.done
	if d.err != nil {
		t.Fatal(d.err)
	}
	if count := d.api.registrations.Load(); count != 1 {
		t.Fatalf("JIT count %d, want 1", count)
	}
	outcome, err := os.ReadFile(filepath.Join(d.cfg.StateDir, "outcome"))
	if err != nil || string(outcome) != "completed\n" {
		t.Fatalf("worker result %q: %v", outcome, err)
	}
	entries, err := os.ReadDir(filepath.Join(d.cfg.StateDir, "vms"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("VMs after cleanup: %v, %v", entries, err)
	}
	for _, secret := range []string{"guest-once-only", "private-pat", "webhook-key", "app-token"} {
		if strings.Contains(d.log.String(), secret) {
			t.Fatal("secret leaked into service logs")
		}
		database, err := os.ReadFile(filepath.Join(d.cfg.StateDir, "controller.db"))
		if err != nil || bytes.Contains(database, []byte(secret)) {
			t.Fatalf("unsafe database: %v", err)
		}
	}
}
