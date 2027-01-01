package webhook

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

type certificates struct {
	host    string
	files   config.TLS
	options Options
	logger  *slog.Logger
	issuer  *issuer
	active  atomic.Pointer[certificate]
}

type certificate struct {
	pair    tls.Certificate
	expires time.Time
}

func newCertificates(
	cfg config.Webhook,
	options Options,
	logger *slog.Logger,
) (*certificates, error) {
	if cfg.PublicHost == "" {
		return nil, errors.New("webhook public host is required")
	}
	if options.ReloadInterval <= 0 {
		options.ReloadInterval = time.Minute
	}
	certs := &certificates{
		host:    strings.ToLower(cfg.PublicHost),
		files:   cfg.TLS,
		options: options,
		logger:  logger,
	}
	if cfg.TLS.ACME == nil {
		return certs, certs.reload()
	}
	if cfg.TLS.CertFile != "" || cfg.TLS.KeyFile != "" {
		return nil, errors.New("webhook TLS cannot combine certificate files and ACME")
	}
	issuer, err := newIssuer(certs.host, *cfg.TLS.ACME, options)
	if err != nil {
		return nil, err
	}
	certs.issuer = issuer
	certs.files = config.TLS{CertFile: issuer.cache, KeyFile: issuer.cache}
	if err := certs.reload(); err != nil && !errors.Is(err, os.ErrNotExist) {
		logger.Warn("cached TLS certificate unavailable, requesting replacement", "error", err)
	}
	return certs, nil
}

func (c *certificates) reload() error {
	chain, err := config.ReadSecret(c.files.CertFile)
	if err != nil {
		return fmt.Errorf("load webhook certificate: %w", err)
	}
	key := chain
	if c.files.CertFile != c.files.KeyFile {
		key, err = config.ReadSecret(c.files.KeyFile)
		if err != nil {
			return fmt.Errorf("load TLS key: %w", err)
		}
	}
	verified, err := c.verify(chain, key)
	if err != nil {
		return err
	}
	c.install(verified)
	return nil
}

func (c *certificates) install(verified *certificate) {
	old := c.active.Swap(verified)
	if old != nil && !time.Now().Before(old.expires) && c.options.OnRecovery != nil {
		c.options.OnRecovery()
	}
}

func (c *certificates) verify(chain, key []byte) (*certificate, error) {
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		return nil, fmt.Errorf("load webhook key pair: %w", err)
	}
	intermediates := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		intermediate, err := x509.ParseCertificate(raw)
		if err != nil {
			return nil, err
		}
		intermediates.AddCert(intermediate)
	}
	chains, err := pair.Leaf.Verify(x509.VerifyOptions{
		DNSName:       c.host,
		Roots:         c.options.Roots,
		Intermediates: intermediates,
	})
	if err != nil {
		return nil, fmt.Errorf("verify webhook certificate: %w", err)
	}
	expires := pair.Leaf.NotAfter
	for _, link := range chains[0] {
		if link.NotAfter.Before(expires) {
			expires = link.NotAfter
		}
	}
	return &certificate{pair: pair, expires: expires}, nil
}

func (c *certificates) valid() bool {
	active := c.active.Load()
	return active != nil && time.Now().Before(active.expires)
}

func (c *certificates) tlsConfig() *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS12,
		NextProtos:         []string{"http/1.1"},
		GetConfigForClient: c.challenge,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			active := c.active.Load()
			if active == nil || !time.Now().Before(active.expires) {
				return nil, errors.New("no valid webhook certificate")
			}
			return &active.pair, nil
		},
	}
}

func (c *certificates) challenge(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	if len(hello.SupportedProtos) != 1 || hello.SupportedProtos[0] != acme.ALPNProto {
		return nil, nil
	}
	if c.issuer != nil && strings.EqualFold(hello.ServerName, c.issuer.serverName) {
		if challenge := c.issuer.challenge.Load(); challenge != nil {
			return challenge, nil
		}
	}
	return nil, errors.New("no matching ACME challenge")
}

func (c *certificates) maintain(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	var warned time.Time
	backoff := min(c.options.ReloadInterval, time.Minute)
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			next, err := c.refresh(ctx)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				c.logger.Error("TLS refresh failed", "error", err, "healthy", c.valid())
				if c.issuer != nil {
					next = backoff
					backoff = min(2*backoff, time.Hour)
				}
			} else {
				backoff = min(c.options.ReloadInterval, time.Minute)
			}
			warned = c.warnBeforeExpiry(warned)
			timer.Reset(next)
		}
	}
}

func (c *certificates) warnBeforeExpiry(previous time.Time) time.Time {
	active := c.active.Load()
	if active == nil || active.expires.Equal(previous) {
		return previous
	}
	lifetime := active.expires.Sub(active.pair.Leaf.NotBefore)
	if time.Until(active.expires) > min(24*time.Hour, lifetime/6) {
		return previous
	}
	c.logger.Warn("webhook certificate near expiry", "expires", active.expires)
	return active.expires
}

func (c *certificates) refresh(ctx context.Context) (time.Duration, error) {
	if c.issuer == nil {
		return c.options.ReloadInterval, c.reload()
	}
	if active := c.active.Load(); active != nil {
		// Renew while a third of the verified lifetime still remains.
		lifetime := active.expires.Sub(active.pair.Leaf.NotBefore)
		if wait := time.Until(active.expires) - lifetime/3; wait > 0 {
			return wait, nil
		}
	}

	orderCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	bundle, err := c.issuer.issue(orderCtx)
	if err != nil {
		return 0, err
	}
	verified, err := c.verify(bundle, bundle)
	if err != nil {
		return 0, err
	}
	if err := savePrivate(c.issuer.cache, bundle); err != nil {
		return 0, fmt.Errorf("persist webhook certificate: %w", err)
	}
	c.install(verified)
	c.logger.Info("installed webhook certificate", "expires", verified.expires)
	return time.Minute, nil
}
