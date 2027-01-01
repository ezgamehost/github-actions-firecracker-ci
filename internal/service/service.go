// Package service connects the controller to GitHub, Firecracker and HTTPS.
package service

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"

	"golang.org/x/sync/errgroup"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/firecracker"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/github"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/scaleset"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/webhook"
)

// Options supplies host integrations. Zero values use the local Firecracker
// host, system trust roots, GitHub.com and the configured TCP listener.
type Options struct {
	Logger *slog.Logger
	GitHub *http.Client
	Host   runner.Host
	Roots  *x509.CertPool
	Listen func(context.Context, string, string) (net.Listener, error)
}

func Run(ctx context.Context, cfg config.Config, opts Options) (result error) {
	if err := cfg.CheckSecrets(); err != nil {
		return err
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Host == nil {
		host, err := localHost(cfg)
		if err != nil {
			return err
		}
		opts.Host = host
	}
	controller, err := runner.Open(cfg, opts.Host, runner.Options{Logger: opts.Logger})
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, controller.Close()) }()
	backends, err := connect(cfg, opts.GitHub, controller)
	if err != nil {
		return err
	}
	workers, ctx := errgroup.WithContext(ctx)
	if cfg.Webhook != nil {
		serve, err := opts.endpoint(ctx, *cfg.Webhook, controller)
		if err != nil {
			return err
		}
		workers.Go(serve)
	}
	opts.Logger.Info("controller started", "pools", len(cfg.Pools), "capacity", cfg.HostMaxRunners)
	workers.Go(func() error { return controller.Run(ctx, backends) })
	return workers.Wait()
}

func localHost(cfg config.Config) (runner.Host, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("running Firecracker requires a Linux host with KVM")
	}
	kvm, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("access KVM: %w", err)
	}
	if err = kvm.Close(); err != nil {
		return nil, err
	}
	fc := cfg.Firecracker
	for _, path := range []string{fc.Binary, fc.Kernel, fc.RootFS} {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || (path == fc.Binary && info.Mode().Perm()&0111 == 0) {
			return nil, fmt.Errorf("invalid Firecracker file %q", path)
		}
	}
	return firecracker.New(fc, cfg.StateDir)
}

func connect(cfg config.Config, client *http.Client, controller *runner.Controller) (
	map[string]runner.Backend, error,
) {
	backends := make(map[string]runner.Backend)
	clients := make(map[string]*github.Client)
	for _, pool := range cfg.Pools {
		credential := cfg.Credentials[pool.Credential]
		api := clients[pool.Credential]
		if api == nil {
			var err error
			api, err = github.NewClient(credential, client)
			if err != nil {
				return nil, fmt.Errorf("credential %q: %w", pool.Credential, err)
			}
			clients[pool.Credential] = api
		}
		backend := runner.Backend{API: api}
		if pool.Source == config.ScaleSetSource {
			set, err := scaleset.New(pool, credential, client)
			if err != nil {
				return nil, fmt.Errorf("pool %q: %w", pool.Name, err)
			}
			backend.Registrar = set
			backend.Listen = func(ctx context.Context) error { return set.Run(ctx, controller) }
		} else {
			backend.Registrar = api.Registrar(pool)
		}
		backends[pool.Name] = backend
	}
	return backends, nil
}

// Bind and validate TLS before any pool can create remote resources.
func (o Options) endpoint(ctx context.Context, cfg config.Webhook, controller *runner.Controller) (
	func() error, error,
) {
	options := webhook.Options{Roots: o.Roots, OnRecovery: controller.RescanWebhooks}
	server, err := webhook.NewWithOptions(cfg, controller.Receive, o.Logger, options)
	if err != nil {
		return nil, err
	}
	if o.Listen == nil {
		o.Listen = (&net.ListenConfig{}).Listen
	}
	listener, err := o.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("bind webhook listener: %w", err)
	}
	for name := range cfg.Hooks {
		o.Logger.Info("GitHub webhook", "url", webhook.URL(cfg.PublicHost, name))
	}
	return func() error { return server.Serve(ctx, listener) }, nil
}
