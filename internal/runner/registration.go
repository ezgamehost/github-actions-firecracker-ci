package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"
)

// Prepare guests concurrently. Before creating registrations, confirm enough
// distinct queued jobs to cover both the existing supply and the new guests.
func (p *pool) provision(ctx context.Context, batch []reservation) error {
	if len(batch) == 0 {
		return nil
	}
	ready := make(chan reservation, len(batch))
	var boots errgroup.Group
	for _, machine := range batch {
		boots.Go(func() error {
			if err := p.controller.host.Boot(ctx, machine.VM); err != nil {
				return fmt.Errorf("boot slot %d: %w", machine.Slot, err)
			}
			ready <- machine
			return nil
		})
	}
	bootErr := boots.Wait()
	close(ready)
	if len(ready) == 0 {
		return bootErr
	}
	if p.backend.Listen == nil {
		if err := p.confirmQueue(ctx); err != nil {
			return err
		}
	}
	var starts errgroup.Group
	for machine := range ready {
		starts.Go(func() error { return p.register(ctx, machine) })
	}
	return errors.Join(bootErr, starts.Wait())
}

func (p *pool) confirmQueue(ctx context.Context) error {
	const query = `
        SELECT repository, job_id, revision FROM jobs WHERE pool=? AND status='queued'
        ORDER BY updated,job_id LIMIT ?`
	rows, err := p.controller.state.db.QueryContext(ctx, query, p.cfg.Name, p.cfg.MaxRunners)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var jobs []jobRef
	for rows.Next() {
		var job jobRef
		if err = rows.Scan(&job.repository, &job.id, &job.revision); err != nil {
			return err
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, job := range jobs {
		if err = p.confirm(ctx, job); err != nil {
			return err
		}
	}
	return nil
}

func (p *pool) register(ctx context.Context, machine reservation) error {
	generation, needed, err := p.claim(ctx, machine.VM)
	if err != nil {
		return err
	}
	if !needed {
		return p.release(ctx, machine)
	}
	registration, err := p.backend.Registrar.Register(ctx, machine.name())
	if err != nil {
		return fmt.Errorf("register %s: %w", machine.name(), err)
	}
	if registration.ID <= 0 || registration.Encoded == "" {
		return errors.New("empty JIT response")
	}

	machine.runnerID = registration.ID
	return p.deliver(ctx, machine, generation, registration.Encoded)
}

// Enroll the handshake before the transactional session check. A disconnect
// either invalidates that check or cancels a pending vsock exchange.
func (p *pool) deliver(
	ctx context.Context,
	machine reservation,
	generation int64,
	encoded string,
) error {
	delivery, cancel := context.WithCancel(ctx)
	defer cancel()
	if p.backend.Listen != nil {
		p.handshakes.Store(machine.ID, cancel)
		defer p.handshakes.Delete(machine.ID)
	}
	deliver, err := p.persistID(ctx, machine, generation)
	if err != nil {
		return err
	}
	if !deliver {
		// Keep the reservation for verified cleanup on the next connected sweep.
		return p.controller.host.Cleanup(ctx, machine.VM)
	}
	if err = p.controller.host.Start(delivery, machine.VM, encoded); err != nil {
		if delivery.Err() != nil && ctx.Err() == nil {
			// A disconnect may have raced a successful send. Inspect first.
			return nil
		}
		return fmt.Errorf("deliver JIT configuration to %s: %w", machine.ID, err)
	}
	p.log.Info("runner started", "vm", machine.ID, "runner", machine.runnerID)
	return nil
}

// Claim the next unit of verified demand and record the intent before the
// non-idempotent POST. A disconnected session cannot authorize a later start.
func (p *pool) claim(ctx context.Context, vm VM) (int64, bool, error) {
	var generation int64
	var needed bool
	err := p.controller.state.write(ctx, func(tx *sql.Tx) error {
		delta, err := p.delta(tx, true)
		if err != nil || delta <= 0 {
			return err
		}
		err = tx.QueryRow("SELECT generation FROM pools WHERE name=?", p.cfg.Name).Scan(&generation)
		if err != nil {
			return err
		}
		_, err = tx.Exec("UPDATE reservations SET registering=1,changed=? WHERE id=?",
			time.Now().UnixNano(), vm.ID)
		needed = err == nil
		return err
	})
	return generation, needed, err
}

func (p *pool) persistID(ctx context.Context, machine reservation, generation int64) (bool, error) {
	var deliver bool
	err := p.controller.state.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE reservations SET runner_id=?,changed=? WHERE id=?",
			machine.runnerID, time.Now().UnixNano(), machine.ID)
		if err != nil {
			return err
		}
		if p.backend.Listen != nil {
			var fresh bool
			err = tx.QueryRow("SELECT online AND generation=? FROM pools WHERE name=?",
				generation, p.cfg.Name).Scan(&fresh)
			if err != nil || !fresh {
				return err
			}
		}
		delta, err := p.delta(tx, true)
		deliver = delta >= 0
		return err
	})
	return deliver, err
}
