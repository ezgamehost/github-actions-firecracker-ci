package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

type API interface {
	Resolve(context.Context, config.Pool) ([]Repository, error)
	Scan(context.Context, Repository) ([]Job, error)
	Job(context.Context, Repository, int64) (Job, error)
}

type Backend struct {
	API       API
	Registrar Registrar
	Listen    func(context.Context) error
}

type Options struct {
	Logger            *slog.Logger
	SweepInterval     time.Duration
	IdleTimeout       time.Duration
	RegistrationGrace time.Duration
}

type Controller struct {
	state   *store
	pools   map[string]*pool
	taps    []string
	host    Host
	options Options
	scans   singleflight.Group
}

type pool struct {
	handshakes     sync.Map // VM ID -> context.CancelFunc for pending scale set deliveries
	nextSlot       int
	controller     *Controller
	cfg            config.Pool
	installationID int64
	labels         map[string]bool
	updates        chan struct{}
	rescan         atomic.Bool
	log            *slog.Logger

	// Only the pool worker changes the current API binding and discovery scope.
	backend  Backend
	repos    map[int64]Repository
	verified map[string]bool
}

func Open(cfg config.Config, host Host, options Options) (*Controller, error) {
	if options.Logger == nil {
		options.Logger = slog.Default()
	}
	if options.SweepInterval <= 0 {
		options.SweepInterval = 2 * time.Second
	}
	if options.IdleTimeout <= 0 {
		options.IdleTimeout = time.Minute
	}
	if options.RegistrationGrace <= 0 {
		options.RegistrationGrace = 30 * time.Second
	}
	state, err := openStore(cfg)
	if err != nil {
		return nil, fmt.Errorf("open runner state: %w", err)
	}
	controller := &Controller{
		state:   state,
		host:    host,
		options: options,
		pools:   make(map[string]*pool),
		taps:    cfg.Firecracker.Taps[:cfg.HostMaxRunners],
	}
	for _, spec := range cfg.Pools {
		controller.pools[spec.Name] = controller.newPool(spec, cfg.Credentials[spec.Credential])
	}
	return controller, nil
}

func (c *Controller) newPool(spec config.Pool, credential config.Credential) *pool {
	worker := &pool{
		cfg:        spec,
		controller: c,
		labels:     make(map[string]bool),
		updates:    make(chan struct{}, 1),
		log:        c.options.Logger.With("pool", spec.Name),
	}
	if credential.App != nil {
		worker.installationID = credential.App.InstallationID
	}
	for _, label := range spec.Labels {
		worker.labels[strings.ToLower(label)] = true
	}
	return worker
}

func (c *Controller) Close() error { return c.state.close() }

func (c *Controller) Run(ctx context.Context, backends map[string]Backend) error {
	for name, p := range c.pools {
		backend := backends[name]
		if backend.API == nil || backend.Registrar == nil ||
			(backend.Listen != nil) != (p.cfg.Source == config.ScaleSetSource) {
			return fmt.Errorf("missing or incompatible GitHub backend for %q", name)
		}
		p.backend = backend
	}
	workers, ctx := errgroup.WithContext(ctx)
	workers.Go(func() error { return c.maintain(ctx) })
	for _, p := range c.pools {
		workers.Go(func() error { return p.run(ctx) })
	}
	return workers.Wait()
}

func (c *Controller) maintain(ctx context.Context) error {
	timer := time.NewTicker(6 * time.Hour)
	defer timer.Stop()
	for ctx.Err() == nil {
		if err := c.state.prune(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
	}
	return nil
}

// RescanWebhooks closes a delivery gap after the TLS endpoint recovers.
func (c *Controller) RescanWebhooks() {
	for _, worker := range c.pools {
		if worker.cfg.Source == config.WebhookSource {
			worker.rescan.Store(true)
			worker.wake()
		}
	}
}

func (p *pool) wake() {
	select {
	case p.updates <- struct{}{}:
	default:
	}
}

// A scope or authentication failure pauses just this pool. Re-resolve before resuming.
func (p *pool) run(ctx context.Context) error {
	delay := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := p.session(ctx)
		if ctx.Err() != nil {
			break
		}
		p.log.Error("pool paused", "error", err, "retry", delay)
		p.pause(ctx, delay)
		delay = min(time.Minute, delay*2)
		if time.Since(started) > 5*time.Minute {
			delay = time.Second
		}
	}
	return nil
}

func (p *pool) session(ctx context.Context) error {
	if err := p.refreshScope(ctx); err != nil {
		return err
	}
	if p.backend.Listen == nil {
		return p.watch(ctx)
	}
	// The listener needs a fresh snapshot after each successful scope verification.
	if err := p.controller.UpdateScale(ctx, p.cfg.Name, ScaleSnapshot{}); err != nil {
		return err
	}
	workers, ctx := errgroup.WithContext(ctx)
	workers.Go(func() error {
		err := p.backend.Listen(ctx)
		if err == nil && ctx.Err() == nil {
			return errors.New("scale set listener stopped")
		}
		return err
	})
	workers.Go(func() error { return p.watch(ctx) })
	return workers.Wait()
}

func (p *pool) watch(ctx context.Context) error {
	sweep := time.NewTicker(p.controller.options.SweepInterval)
	defer sweep.Stop()
	nextScope := time.Now().Add(5 * time.Minute)
	var nextScan time.Time
	for ctx.Err() == nil {
		if time.Now().After(nextScope) {
			if err := p.refreshScope(ctx); err != nil {
				return err
			}
			nextScope = time.Now().Add(5 * time.Minute)
		}
		if p.scanDue(nextScan) {
			if err := p.scan(ctx); err != nil {
				return err
			}
			nextScan = time.Now().Add(p.interval())
		}
		if err := p.reconcile(ctx); err != nil {
			return err
		}
		p.wait(ctx, sweep.C, nextScan)
	}
	return nil
}

func (p *pool) wait(ctx context.Context, sweep <-chan time.Time, nextScan time.Time) {
	select {
	case <-ctx.Done():
	case <-p.updates:
	case <-sweep:
	case <-pollTimer(nextScan):
	}
}

func (p *pool) scanDue(nextScan time.Time) bool {
	return p.backend.Listen == nil && (p.rescan.Swap(false) || time.Now().After(nextScan))
}

func pollTimer(deadline time.Time) <-chan time.Time {
	if deadline.IsZero() {
		return nil
	}
	return time.After(time.Until(deadline))
}

// Continue discarding used disks during an outage. This runs only when the
// session has stopped, so a boot in progress cannot be mistaken for an orphan.
func (p *pool) pause(ctx context.Context, delay time.Duration) {
	retry := time.NewTimer(delay)
	defer retry.Stop()
	sweep := time.NewTicker(p.controller.options.SweepInterval)
	defer sweep.Stop()
	for ctx.Err() == nil {
		if err := p.cleanupLocal(ctx); err != nil && ctx.Err() == nil {
			p.log.Warn("local VM cleanup failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			return
		case <-sweep.C:
		}
	}
}
