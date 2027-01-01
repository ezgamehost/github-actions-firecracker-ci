// Package webhook accepts signed GitHub events over HTTPS.
package webhook

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

const pathPrefix = "/webhooks/github/"

// URL uses the public address independently of the listener's bind address.
func URL(host, hook string) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host + pathPrefix + hook
}

// Options permits a private trust store and ACME directory for isolated deployments.
type Options struct {
	Roots          *x509.CertPool
	DirectoryURL   string
	ReloadInterval time.Duration
	// OnRecovery requests a rescan after an expired certificate is replaced.
	// It runs on the renewal worker and must not block.
	OnRecovery func()
}

type Server struct {
	certs   *certificates
	hooks   map[string]config.Hook
	receive func(context.Context, runner.Delivery) error
	logger  *slog.Logger
	pending chan struct{}
}

func New(
	cfg config.Webhook,
	receive func(context.Context, runner.Delivery) error,
	logger *slog.Logger,
) (*Server, error) {
	return NewWithOptions(cfg, receive, logger, Options{})
}

func NewWithOptions(
	cfg config.Webhook,
	receive func(context.Context, runner.Delivery) error,
	logger *slog.Logger,
	options Options,
) (*Server, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if len(cfg.Hooks) == 0 || receive == nil {
		return nil, errors.New("webhook requires hooks and a delivery handler")
	}
	for name, hook := range cfg.Hooks {
		if _, err := secret(hook.SecretFile); err != nil {
			return nil, fmt.Errorf("webhook %q secret: %w", name, err)
		}
	}

	certs, err := newCertificates(cfg, options, logger)
	if err != nil {
		return nil, err
	}
	return &Server{
		hooks:   cfg.Hooks,
		receive: receive,
		logger:  logger,
		certs:   certs,
		pending: make(chan struct{}, 8),
	}, nil
}

// Serve closes the listener and drains accepted deliveries when ctx is cancelled.
func (s *Server) Serve(ctx context.Context, listener net.Listener) error {
	server := &http.Server{
		Handler:           http.HandlerFunc(s.handle),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      9 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(s.logger.Handler(), slog.LevelDebug),
	}
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var workers sync.WaitGroup
	workers.Go(func() { s.certs.maintain(serveCtx) })
	workers.Go(func() {
		<-serveCtx.Done()
		drain, stop := context.WithTimeout(context.Background(), 9*time.Second)
		defer stop()
		if err := server.Shutdown(drain); err != nil {
			_ = server.Close()
		}
	})

	err := server.Serve(tls.NewListener(listener, s.certs.tlsConfig()))
	cancel()
	workers.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
