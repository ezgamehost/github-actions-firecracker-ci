package runner

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Only one reconciliation runs per pool. The pool's input transactions can
// continue while new guests boot in parallel.
func (p *pool) reconcile(ctx context.Context) error {
	if p.backend.Listen != nil {
		var online bool
		err := p.controller.state.db.QueryRowContext(ctx,
			"SELECT online FROM pools WHERE name=?", p.cfg.Name).Scan(&online)
		if err != nil {
			return err
		}
		if !online {
			return p.cleanupLocal(ctx)
		}
	}
	idle, err := p.recover(ctx)
	if err != nil {
		return err
	}
	batch, surplus, err := p.reserve(ctx)
	if err != nil {
		return err
	}
	if surplus > 0 {
		return p.retire(ctx, idle, surplus)
	}
	return p.provision(ctx, batch)
}

func (p *pool) recover(ctx context.Context) ([]reservation, error) {
	machines, err := p.reservations(ctx)
	if err != nil {
		return nil, err
	}
	var idle []reservation
	var refreshQueue bool
	for _, machine := range machines {
		active, err := p.recoverVM(ctx, machine)
		if err != nil {
			return nil, err
		}
		if !active && machine.registering && machine.firstAbsent == 0 {
			refreshQueue = true
		}
		if active && machine.assignment == 0 && machine.age() >= p.controller.options.IdleTimeout {
			idle = append(idle, machine)
		}
	}
	// An exited runner may have finished before its completion event arrived.
	// Refresh queued jobs before booting a replacement for stale demand.
	if refreshQueue && p.backend.Listen == nil {
		return idle, p.confirmQueue(ctx)
	}
	return idle, nil
}

// An interrupted boot or registration has no reusable JIT configuration.
// Unknown guests remain reserved until their identity can be checked.
func (p *pool) recoverVM(ctx context.Context, machine reservation) (bool, error) {
	status, err := p.controller.host.Inspect(ctx, machine.VM)
	if err != nil {
		return false, err
	}
	switch status {
	case Running:
		if machine.runnerID == 0 {
			return false, fmt.Errorf("unidentified active VM %s", machine.ID)
		}
		return p.verifyActive(ctx, machine)
	case Ready, Missing, Exited:
		return false, p.release(ctx, machine)
	default:
		return false, fmt.Errorf("unknown state for VM %s", machine.ID)
	}
}

func (r reservation) age() time.Duration { return time.Since(time.Unix(0, r.changed)) }

func (p *pool) retire(ctx context.Context, idle []reservation, surplus int) error {
	for _, machine := range idle {
		if surplus == 0 {
			break
		}
		stopped, err := p.controller.host.StopIdle(ctx, machine.VM)
		if err != nil {
			return err
		}
		if !stopped {
			continue
		}
		if err = p.release(ctx, machine); err != nil {
			return err
		}
		surplus--
	}
	return nil
}

func (p *pool) release(ctx context.Context, machine reservation) error {
	if err := p.controller.host.Cleanup(ctx, machine.VM); err != nil {
		return err
	}
	if machine.registering {
		if err := p.unregister(ctx, machine); err != nil {
			if errors.Is(err, errPending) {
				return nil
			}
			return err
		}
	}
	_, err := p.controller.state.db.ExecContext(
		ctx,
		"DELETE FROM reservations WHERE id=?",
		machine.ID,
	)
	return err
}

func (p *pool) unregister(ctx context.Context, machine reservation) error {
	remote, err := p.backend.Registrar.Find(ctx, machine.name())
	if err != nil {
		return err
	}
	if remote.ID == 0 {
		// An ambiguous POST might not have appeared in a list response yet.
		if machine.runnerID == 0 {
			return p.confirmAbsent(ctx, machine)
		}
		return nil
	}
	if remote.Name != machine.name() || (machine.runnerID != 0 && remote.ID != machine.runnerID) {
		return fmt.Errorf("cannot verify ownership of runner %s", machine.name())
	}
	if remote.Busy {
		return fmt.Errorf("runner %s still busy", machine.name())
	}
	return p.backend.Registrar.Remove(ctx, remote.ID)
}

var errPending = errors.New("waiting for a second registration lookup")

// Start the grace period on the first negative lookup, not at the beginning
// of a possibly long API request. A second lookup must also report absence.
func (p *pool) confirmAbsent(ctx context.Context, machine reservation) error {
	grace := p.controller.options.RegistrationGrace
	if machine.firstAbsent == 0 {
		_, err := p.controller.state.db.ExecContext(ctx,
			"UPDATE reservations SET first_absent=? WHERE id=?", time.Now().UnixNano(), machine.ID)
		if err != nil {
			return err
		}
	} else if time.Since(time.Unix(0, machine.firstAbsent)) >= grace {
		return nil
	}
	return errPending
}

func (p *pool) cleanupLocal(ctx context.Context) error {
	machines, err := p.reservations(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, machine := range machines {
		status, err := p.controller.host.Inspect(ctx, machine.VM)
		if err == nil && (status == Ready || status == Exited) {
			err = p.controller.host.Cleanup(ctx, machine.VM)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
