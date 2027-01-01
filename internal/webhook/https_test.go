package webhook_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/webhook"
)

type authority struct {
	key   *ecdsa.PrivateKey
	root  *x509.Certificate
	roots *x509.CertPool
	until time.Time
}

func requireSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func testAuthority(t *testing.T) authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	requireSuccess(t, err)
	root := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "Test webhook root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(48 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	requireSuccess(t, err)
	root, err = x509.ParseCertificate(der)
	requireSuccess(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	return authority{key: key, root: root, roots: roots, until: time.Now().Add(24 * time.Hour)}
}

func (a authority) issue(request *x509.CertificateRequest) ([]byte, error) {
	template := &x509.Certificate{
		NotBefore:   time.Now().Add(-time.Minute),
		NotAfter:    a.until,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:    request.DNSNames,
		IPAddresses: request.IPAddresses,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.root, request.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	leaf := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: a.root.Raw})
	return append(leaf, root...), nil
}

func (a authority) pair(t *testing.T, host string) (chain, private []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	requireSuccess(t, err)
	request := &x509.CertificateRequest{PublicKey: &key.PublicKey}
	if ip := net.ParseIP(host); ip != nil {
		request.IPAddresses = []net.IP{ip}
	} else {
		request.DNSNames = []string{host}
	}
	chain, err = a.issue(request)
	requireSuccess(t, err)
	raw, err := x509.MarshalECPrivateKey(key)
	requireSuccess(t, err)
	return chain, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw})
}

const hookSecret = "a-long-random-GitHub-hook-secret"

func (a authority) files(t *testing.T, host string) config.Webhook {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Webhook{
		PublicHost: host,
		Listen:     "127.0.0.1:0",
		Hooks:      map[string]config.Hook{"ci": {SecretFile: filepath.Join(dir, "secret")}},
		TLS: config.TLS{
			CertFile: filepath.Join(dir, "fullchain.pem"),
			KeyFile:  filepath.Join(dir, "key.pem"),
		},
	}
	chain, key := a.pair(t, host)
	requireSuccess(t, os.WriteFile(cfg.TLS.CertFile, chain, 0600))
	requireSuccess(t, os.WriteFile(cfg.TLS.KeyFile, key, 0600))
	requireSuccess(t, os.WriteFile(cfg.Hooks["ci"].SecretFile, []byte(hookSecret+"\n"), 0600))
	return cfg
}

type endpoint struct {
	client    *http.Client
	url       string
	delivered chan runner.Delivery
}

func (e *endpoint) receive(_ context.Context, delivery runner.Delivery) error {
	if delivery.ID == "storage-unavailable" {
		return errors.New("database offline")
	}
	e.delivered <- delivery
	return nil
}

func startServer(
	t *testing.T,
	cfg config.Webhook,
	options webhook.Options,
	listener net.Listener,
) *endpoint {
	t.Helper()
	dial := &net.Dialer{Timeout: time.Second}
	transport := &http.Transport{
		DisableKeepAlives:     true,
		ExpectContinueTimeout: 2 * time.Second,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial.DialContext(ctx, network, listener.Addr().String())
		},
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: options.Roots},
	}
	port := &endpoint{
		client:    &http.Client{Transport: transport, Timeout: 3 * time.Second},
		url:       webhook.URL(cfg.PublicHost, "ci"),
		delivered: make(chan runner.Delivery, 16),
	}
	logger := slog.New(slog.NewTextHandler(t.Output(), nil))
	server, err := webhook.NewWithOptions(cfg, port.receive, logger, options)
	requireSuccess(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-stopped:
			requireSuccess(t, err)
		case <-time.After(3 * time.Second):
			t.Error("HTTPS server did not drain")
		}
	})
	return port
}

func serveFiles(t *testing.T, cfg config.Webhook, issuer authority) *endpoint {
	t.Helper()
	listener, err := net.Listen("tcp", cfg.Listen)
	requireSuccess(t, err)
	options := webhook.Options{Roots: issuer.roots, ReloadInterval: 20 * time.Millisecond}
	return startServer(t, cfg, options, listener)
}

func TestHTTPSDeliveryAddresses(t *testing.T) {
	issuer := testAuthority(t)
	for _, host := range []string{"hooks.example.com", "203.0.113.10", "2001:db8::42"} {
		t.Run(host, func(t *testing.T) {
			cfg := issuer.files(t, host)
			site := serveFiles(t, cfg, issuer)
			request := site.request(t, "ping", "{}")
			if request.URL.Hostname() != host || request.URL.Path != "/webhooks/github/ci" {
				t.Fatalf("wrong public address %s", site.url)
			}
			site.send(t, request, http.StatusNoContent)
		})
	}
}

func TestHTTPSStartupFailsClosed(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	site := &endpoint{}
	options := webhook.Options{Roots: issuer.roots}
	if _, err := webhook.New(cfg, site.receive, nil); err == nil {
		t.Fatal("accepted an untrusted certificate chain")
	}
	cases := []struct {
		name string
		edit func(*config.Webhook)
	}{
		{"no public host", func(cfg *config.Webhook) { cfg.PublicHost = "" }},
		{"other domain", func(cfg *config.Webhook) { cfg.PublicHost = "unrelated.example" }},
		{"DNS certificate for IP", func(cfg *config.Webhook) { cfg.PublicHost = "192.0.2.1" }},
		{"missing key", func(cfg *config.Webhook) { cfg.TLS.KeyFile = "" }},
		{"missing chain", func(cfg *config.Webhook) { cfg.TLS.CertFile = "" }},
		{"no hook", func(cfg *config.Webhook) { cfg.Hooks = nil }},
		{"mixed TLS modes", func(cfg *config.Webhook) { cfg.TLS.ACME = &config.ACME{} }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			bad := cfg
			test.edit(&bad)
			if _, err := webhook.NewWithOptions(bad, site.receive, nil, options); err == nil {
				t.Fatal("invalid webhook configuration succeeded")
			}
		})
	}
	requireSuccess(t, os.WriteFile(cfg.Hooks["ci"].SecretFile, []byte("\n"), 0600))
	if _, err := webhook.NewWithOptions(cfg, site.receive, nil, options); err == nil {
		t.Fatal("accepted a blank secret")
	}
}

func TestCertificateRotationKeepsValidPairUntilReplacement(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	site := serveFiles(t, cfg, issuer)
	previous := site.send(t, site.request(t, "ping", "{}"), http.StatusNoContent)
	chain, key := issuer.pair(t, cfg.PublicHost)
	requireSuccess(t, os.WriteFile(cfg.TLS.CertFile, chain, 0600))

	// Two reload periods pass with the public certificate and private key out of sync.
	time.Sleep(45 * time.Millisecond)
	retained := site.send(t, site.request(t, "ping", "{}"), http.StatusNoContent)
	if !retained.Equal(previous) {
		t.Fatal("a partial rotation replaced the original pair")
	}
	requireSuccess(t, os.WriteFile(cfg.TLS.KeyFile, key, 0600))
	awaitReplacement(t, site, previous)
}

func awaitReplacement(t *testing.T, site *endpoint, previous *x509.Certificate) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		current := site.send(t, site.request(t, "ping", "{}"), http.StatusNoContent)
		if !current.Equal(previous) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("new certificate never became active")
}

func TestExpiryBlocksExistingConnectionsAndRecoveryRescans(t *testing.T) {
	t.Parallel()
	issuer := testAuthority(t)
	short := issuer
	short.until = time.Now().Add(2 * time.Second).Truncate(time.Second)
	cfg := short.files(t, "hooks.example.com")
	listener, err := net.Listen("tcp", cfg.Listen)
	requireSuccess(t, err)
	rescans := make(chan struct{}, 2)
	options := webhook.Options{
		Roots: issuer.roots, ReloadInterval: 50 * time.Millisecond,
		OnRecovery: func() { rescans <- struct{}{} },
	}
	site := startServer(t, cfg, options, listener)
	transport := site.client.Transport.(*http.Transport)
	transport.DisableKeepAlives = false
	defer transport.CloseIdleConnections()
	site.send(t, site.request(t, "ping", "{}"), 204)

	// Keep the TLS connection open past expiry. A previous handshake must
	// not let this signed request reach the job queue.
	time.Sleep(time.Until(short.until))
	site.send(t, site.request(t, "workflow_job", queuedJob), 503)
	if len(site.delivered) != 0 {
		t.Fatal("delivered work after TLS expired")
	}
	chain, key := issuer.pair(t, cfg.PublicHost)
	requireSuccess(t, os.WriteFile(cfg.TLS.CertFile, chain, 0600))
	requireSuccess(t, os.WriteFile(cfg.TLS.KeyFile, key, 0600))
	select {
	case <-rescans:
	case <-time.After(3 * time.Second):
		t.Fatal("no missed-work scan requested on TLS recovery")
	}
	transport.CloseIdleConnections()
	site.send(t, site.request(t, "workflow_job", queuedJob), 202)
}

func TestInvalidACMEStoragePreventsStartup(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "ci.example.com")
	dir := t.TempDir()
	path := filepath.Join(dir, "account.key")
	requireSuccess(t, os.WriteFile(path, []byte("corrupt key"), 0600))
	site := &endpoint{}
	for _, stateDir := range []string{dir, path} {
		cfg.TLS = config.TLS{ACME: &config.ACME{StateDir: stateDir, Email: "ops@example.com"}}
		if _, err := webhook.New(cfg, site.receive, nil); err == nil {
			t.Fatalf("started with invalid ACME storage %s", stateDir)
		}
	}
	requireSuccess(t, os.Remove(path))
	requireSuccess(t, os.Mkdir(path, 0700))
	cfg.TLS.ACME.StateDir = dir
	if _, err := webhook.New(cfg, site.receive, nil); err == nil {
		t.Fatal("accepted a directory in place of an ACME account key")
	}
}
