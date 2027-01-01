package webhook

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"golang.org/x/crypto/acme"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

type issuer struct {
	client     *acme.Client
	identifier acme.AuthzID
	serverName string
	email      string
	cache      string
	challenge  atomic.Pointer[tls.Config]
}

func newIssuer(host string, settings config.ACME, options Options) (*issuer, error) {
	if err := os.MkdirAll(settings.StateDir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(settings.StateDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("ACME state_dir must be a private directory (0700)")
	}
	key, err := accountKey(filepath.Join(settings.StateDir, "account.key"))
	if err != nil {
		return nil, fmt.Errorf("load ACME account: %w", err)
	}
	client := &acme.Client{
		Key:          key,
		DirectoryURL: options.DirectoryURL,
		UserAgent:    "firecracker-ci",
	}
	if options.Roots != nil {
		client.HTTPClient = &http.Client{Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: options.Roots, MinVersion: tls.VersionTLS12},
		}}
	}
	identifier := acme.AuthzID{Type: "dns", Value: host}
	serverName := host
	if ip := net.ParseIP(host); ip != nil {
		identifier = acme.AuthzID{Type: "ip", Value: ip.String()}
		serverName = reverseName(ip)
	}
	name := fmt.Sprintf("cert-%x.pem", sha256.Sum256([]byte(identifier.Value)))
	return &issuer{
		client:     client,
		identifier: identifier,
		serverName: serverName,
		email:      settings.Email,
		cache:      filepath.Join(settings.StateDir, name),
	}, nil
}

// RFC 8738 uses reverse DNS for challenge SNI because SNI excludes IP literals.
func reverseName(ip net.IP) string {
	if addr := ip.To4(); addr != nil {
		return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", addr[3], addr[2], addr[1], addr[0])
	}
	digits := hex.EncodeToString(ip)
	var name strings.Builder
	for index := len(digits) - 1; index >= 0; index-- {
		name.WriteByte(digits[index])
		name.WriteByte('.')
	}
	name.WriteString("ip6.arpa")
	return name.String()
}

func (i *issuer) issue(ctx context.Context) ([]byte, error) {
	account := &acme.Account{Contact: []string{"mailto:" + i.email}}
	_, err := i.client.Register(ctx, account, acme.AcceptTOS)
	if err != nil && !errors.Is(err, acme.ErrAccountAlreadyExists) {
		return nil, fmt.Errorf("register ACME account: %w", err)
	}
	var options []acme.OrderOption
	if i.identifier.Type == "ip" {
		options = append(options, acme.WithOrderIssuanceProfile("shortlived"))
	}
	order, err := i.client.AuthorizeOrder(ctx, []acme.AuthzID{i.identifier}, options...)
	if err != nil {
		return nil, fmt.Errorf("order webhook certificate: %w", err)
	}
	for _, location := range order.AuthzURLs {
		if err := i.authorize(ctx, location); err != nil {
			return nil, fmt.Errorf("authorize webhook host: %w", err)
		}
	}
	ready, err := i.client.WaitOrder(ctx, order.URI)
	if err != nil {
		return nil, err
	}
	return i.finalize(ctx, ready)
}

func (i *issuer) authorize(ctx context.Context, location string) error {
	auth, err := i.client.GetAuthorization(ctx, location)
	if err != nil {
		return err
	}
	if auth.Identifier != i.identifier || auth.Wildcard {
		return errors.New("unexpected ACME identifier")
	}
	if auth.Status == acme.StatusValid {
		return nil
	}
	for _, challenge := range auth.Challenges {
		if challenge.Type == "tls-alpn-01" {
			return i.solve(ctx, auth.URI, challenge)
		}
	}
	return errors.New("certificate authority does not offer TLS-ALPN-01")
}

func (i *issuer) solve(ctx context.Context, location string, challenge *acme.Challenge) error {
	proof, err := i.client.TLSALPN01ChallengeCert(challenge.Token, i.identifier.Value)
	if err != nil {
		return err
	}
	i.challenge.Store(&tls.Config{
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{acme.ALPNProto},
		Certificates: []tls.Certificate{proof},
	})
	defer i.challenge.Store(nil)

	if _, err := i.client.Accept(ctx, challenge); err != nil {
		return err
	}
	_, err = i.client.WaitAuthorization(ctx, location)
	return err
}

func (i *issuer) finalize(ctx context.Context, order *acme.Order) ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	var request x509.CertificateRequest
	if i.identifier.Type == "ip" {
		request.IPAddresses = []net.IP{net.ParseIP(i.identifier.Value)}
	} else {
		request.DNSNames = []string{i.identifier.Value}
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &request, key)
	if err != nil {
		return nil, err
	}
	chain, _, err := i.client.CreateCertFromOrder(ctx, order, csr, true)
	if err != nil {
		return nil, err
	}
	bundle := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private})
	for _, der := range chain {
		block := &pem.Block{Type: "CERTIFICATE", Bytes: der}
		bundle = append(bundle, pem.EncodeToMemory(block)...)
	}
	return bundle, nil
}
