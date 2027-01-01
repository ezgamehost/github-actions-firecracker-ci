package webhook_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/webhook"
)

// The CA drives a real challenge handshake against the webhook listener before
// signing the controller's CSR. All requests stay on loopback.
type acmeService struct {
	t           *testing.T
	signing     authority
	address     string
	expectedSNI string
	identifier  acme.AuthzID
	profile     string

	mu        sync.Mutex
	nonce     int
	validated bool
	chain     []byte
}

func (ca *acmeService) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ca.mu.Lock()
	defer ca.mu.Unlock()
	ca.nonce++
	w.Header().Set("Replay-Nonce", fmt.Sprint(ca.nonce))
	base := "http://" + r.Host
	switch r.URL.Path {
	case "/directory":
		jsonReply(w, map[string]any{
			"newNonce":   base + "/nonce",
			"newAccount": base + "/account",
			"newOrder":   base + "/orders",
			"meta": map[string]any{
				"profiles":       map[string]string{"shortlived": base + "/shortlived"},
				"termsOfService": base + "/terms",
			},
		})
	case "/nonce":
		w.WriteHeader(http.StatusNoContent)
	case "/account":
		w.Header().Set("Location", base+"/account/1")
		w.WriteHeader(http.StatusCreated)
		jsonReply(w, map[string]string{"status": "valid"})
	case "/orders":
		ca.order(w, r, base)
	case "/authorization":
		ca.authorization(w, base)
	case "/challenge":
		ca.challenge(w)
	case "/order/1":
		jsonReply(w, map[string]string{"status": "ready", "finalize": base + "/finalize"})
	case "/finalize":
		ca.finalize(w, r, base)
	case "/certificate":
		_, _ = w.Write(ca.chain)
	default:
		ca.t.Errorf("unexpected ACME request to %s", r.URL)
		w.WriteHeader(http.StatusBadRequest)
	}
}

func jsonReply(w http.ResponseWriter, payload any) {
	_ = json.NewEncoder(w).Encode(payload)
}

func decodePayload(r *http.Request, target any) error {
	var envelope struct{ Payload string }
	if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
		return err
	}
	raw, err := base64.RawURLEncoding.DecodeString(envelope.Payload)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func (ca *acmeService) order(w http.ResponseWriter, r *http.Request, base string) {
	var order struct {
		Identifiers []acme.AuthzID
		Profile     string
	}
	if err := decodePayload(r, &order); err != nil {
		ca.t.Error(err)
	}
	if len(order.Identifiers) != 1 || order.Identifiers[0] != ca.identifier ||
		order.Profile != ca.profile {
		ca.t.Errorf("incorrect ACME order %+v", order)
	}
	w.Header().Set("Location", base+"/order/1")
	w.WriteHeader(http.StatusCreated)
	jsonReply(w, map[string]any{
		"status":         "pending",
		"authorizations": []string{base + "/authorization"},
	})
}

func (ca *acmeService) authorization(w http.ResponseWriter, base string) {
	status := "pending"
	if ca.validated {
		status = "valid"
	}
	jsonReply(w, map[string]any{
		"status":     status,
		"identifier": ca.identifier,
		"challenges": []map[string]string{
			{"type": "http-01", "url": base + "/unexpected"},
			{"type": "tls-alpn-01", "token": "challenge", "url": base + "/challenge"},
		},
	})
}

func (ca *acmeService) challenge(w http.ResponseWriter) {
	err := ca.probe("unknown.example")
	if err == nil {
		ca.t.Error("unexpected host received an ACME challenge certificate")
	}
	if err := ca.probe(ca.expectedSNI); err != nil {
		ca.t.Errorf("CA challenge handshake: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	ca.validated = true
	jsonReply(w, map[string]string{"type": "tls-alpn-01", "status": "valid"})
}

func (ca *acmeService) probe(name string) error {
	connection, err := tls.DialWithDialer(
		&net.Dialer{Timeout: time.Second},
		"tcp", ca.address,
		&tls.Config{
			ServerName: name,
			NextProtos: []string{acme.ALPNProto},
			// Challenge certificates are self-signed with a critical ACME extension.
			InsecureSkipVerify: true,
			VerifyConnection:   ca.verifyProof,
		},
	)
	if err != nil {
		return err
	}
	return connection.Close()
}

func (ca *acmeService) verifyProof(state tls.ConnectionState) error {
	if state.NegotiatedProtocol != acme.ALPNProto || len(state.PeerCertificates) != 1 {
		return errors.New("unexpected challenge protocol or chain")
	}
	proof := state.PeerCertificates[0]
	if err := proof.VerifyHostname(ca.identifier.Value); err != nil {
		return err
	}
	for _, extension := range proof.Extensions {
		if extension.Id.String() == "1.3.6.1.5.5.7.1.31" && extension.Critical {
			return nil
		}
	}
	return errors.New("missing critical ACME extension")
}

func (ca *acmeService) finalize(w http.ResponseWriter, r *http.Request, base string) {
	var body struct{ CSR string }
	if err := decodePayload(r, &body); err != nil {
		ca.t.Error(err)
	}
	data, err := base64.RawURLEncoding.DecodeString(body.CSR)
	if err != nil {
		ca.t.Error(err)
	}
	request, err := x509.ParseCertificateRequest(data)
	if err != nil || !ca.validated {
		ca.t.Errorf("finalization failed validation: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := request.CheckSignature(); err != nil {
		ca.t.Error(err)
	}
	ca.chain, err = ca.signing.issue(request)
	if err != nil {
		ca.t.Error(err)
	}
	jsonReply(w, map[string]string{"status": "valid", "certificate": base + "/certificate"})
}

func TestACMECertificateLifecycle(t *testing.T) {
	for _, test := range []struct {
		host string
		sni  string
	}{
		{"ci.example.com", "ci.example.com"},
		{"203.0.113.10", "10.113.0.203.in-addr.arpa"},
		{"2001:db8::1", "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.8.b.d.0.1.0.0.2.ip6.arpa"},
	} {
		t.Run(test.host, func(t *testing.T) {
			issuer := testAuthority(t)
			cfg := issuer.files(t, test.host)
			dir := filepath.Join(t.TempDir(), "acme")
			cfg.TLS = config.TLS{ACME: &config.ACME{StateDir: dir, Email: "ops@example.com"}}
			service := &acmeService{
				t:           t,
				signing:     issuer,
				expectedSNI: test.sni,
				identifier:  acme.AuthzID{Type: "dns", Value: test.host},
			}
			if net.ParseIP(test.host) != nil {
				service.profile = "shortlived"
				service.identifier.Type = "ip"
			}
			ca := httptest.NewServer(service)
			options := webhook.Options{Roots: issuer.roots, DirectoryURL: ca.URL + "/directory"}
			var installed *x509.Certificate
			t.Run("issue", func(t *testing.T) {
				listener, err := net.Listen("tcp", cfg.Listen)
				requireSuccess(t, err)
				service.address = listener.Addr().String()
				site := startServer(t, cfg, options, listener)
				installed = awaitCertificate(t, site)
			})
			ca.Close()
			if installed == nil {
				t.Fatal("no ACME certificate issued")
			}
			assertPrivateState(t, dir)
			t.Run("restart without CA", func(t *testing.T) {
				listener, err := net.Listen("tcp", cfg.Listen)
				requireSuccess(t, err)
				site := startServer(t, cfg, options, listener)
				cached := site.send(t, site.request(t, "ping", "{}"), http.StatusNoContent)
				if !installed.Equal(cached) {
					t.Fatal("server discarded a valid cached certificate")
				}
			})
		})
	}
}

func awaitCertificate(t *testing.T, site *endpoint) *x509.Certificate {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		request := site.request(t, "ping", "{}")
		result, err := site.client.Do(request)
		if err == nil {
			requireSuccess(t, result.Body.Close())
			if result.StatusCode != http.StatusNoContent {
				t.Fatalf("HTTPS ACME endpoint returned status %d", result.StatusCode)
			}
			return result.TLS.PeerCertificates[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("certificate issuance timed out")
	return nil
}

func assertPrivateState(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	requireSuccess(t, err)
	if len(files) != 2 {
		t.Fatalf("expected an account key and one certificate bundle, got %v", files)
	}
	for _, file := range files {
		info, err := file.Info()
		requireSuccess(t, err)
		if info.Mode().Perm()&0077 != 0 {
			t.Errorf("ACME state exposed at %s", info.Name())
		}
	}
}

func TestACMERetriesWithoutServingAnUnexpectedHost(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "hooks.example.com")
	cfg.TLS = config.TLS{
		ACME: &config.ACME{StateDir: filepath.Join(t.TempDir(), "acme"), Email: "ops@example.com"},
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	requireSuccess(t, err)
	service := &acmeService{
		t:           t,
		signing:     issuer,
		address:     listener.Addr().String(),
		expectedSNI: cfg.PublicHost,
		identifier:  acme.AuthzID{Type: "dns", Value: cfg.PublicHost},
	}

	var account, order atomic.Bool
	var authorizations atomic.Int32
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/account" && !account.Swap(true) ||
			r.URL.Path == "/orders" && !order.Swap(true) {
			w.WriteHeader(http.StatusForbidden)
			jsonReply(w, map[string]string{"detail": "temporary access policy"})
			return
		}
		if r.URL.Path == "/authorization" {
			switch authorizations.Add(1) {
			case 1:
				jsonReply(w, map[string]any{
					"status": "pending", "identifier": acme.DomainIDs("unexpected.example")[0],
				})
				return
			case 2:
				// A matching identifier with no TLS-ALPN-01 challenge is also unusable.
				jsonReply(w, map[string]any{"status": "pending", "identifier": service.identifier})
				return
			}
		}
		service.ServeHTTP(w, r)
	}))
	defer ca.Close()
	options := webhook.Options{
		Roots: issuer.roots, DirectoryURL: ca.URL + "/directory",
		ReloadInterval: 10 * time.Millisecond,
	}
	site := startServer(t, cfg, options, listener)
	awaitCertificate(t, site)
	if authorizations.Load() < 4 {
		t.Fatal("certificate issued before a valid authorization completed")
	}
}

func TestACMERenewsCachedPairWithoutInterruptingDelivery(t *testing.T) {
	issuer := testAuthority(t)
	cfg := issuer.files(t, "hooks.example.com")
	cfg.TLS = config.TLS{
		ACME: &config.ACME{StateDir: filepath.Join(t.TempDir(), "acme"), Email: "ops@example.com"},
	}
	service := &acmeService{
		t:          t,
		signing:    issuer,
		identifier: acme.AuthzID{Type: "dns", Value: cfg.PublicHost},
		validated:  true, // The CA can reuse a previous authorization.
	}
	var original *x509.Certificate
	t.Run("bootstrap", func(t *testing.T) {
		// This pair will already be in the final third of its validity at restart.
		service.signing.until = time.Now().Add(20 * time.Second)
		ca := httptest.NewServer(service)
		defer ca.Close()
		options := webhook.Options{Roots: issuer.roots, DirectoryURL: ca.URL + "/directory"}
		listener, err := net.Listen("tcp", cfg.Listen)
		requireSuccess(t, err)
		original = awaitCertificate(t, startServer(t, cfg, options, listener))
	})
	if original == nil {
		t.Fatal("bootstrap failed")
	}

	service.signing = issuer
	renew := make(chan struct{})
	ca := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-renew:
			service.ServeHTTP(w, r)
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(ca.Close)
	listener, err := net.Listen("tcp", cfg.Listen)
	requireSuccess(t, err)
	options := webhook.Options{Roots: issuer.roots, DirectoryURL: ca.URL + "/directory"}
	site := startServer(t, cfg, options, listener)
	served := site.send(t, site.request(t, "ping", "{}"), http.StatusNoContent)
	close(renew)
	if !served.Equal(original) {
		t.Fatal("valid certificate lost while renewal was pending")
	}
	awaitReplacement(t, site, original)
}
