package runner

import (
	"context"
	"errors"
	"fmt"
)

// Verify each surviving registration after restart and scope refresh. The
// guest gate still has the final say over whether an idle stop is safe.
func (p *pool) verifyActive(ctx context.Context, machine reservation) (bool, error) {
	if p.verified[machine.ID] {
		return true, nil
	}
	remote, err := p.backend.Registrar.Find(ctx, machine.name())
	if err != nil {
		return false, err
	}
	switch {
	case remote.ID == 0:
		return false, p.recoverMissing(ctx, machine)
	case remote.ID != machine.runnerID || remote.Name != machine.name():
		return false, fmt.Errorf("cannot verify ownership of running guest %s", machine.name())
	}
	if machine.firstAbsent != 0 || remote.Busy {
		if err = p.rememberOwner(ctx, machine, remote.Busy); err != nil {
			return false, err
		}
	}
	p.verified[machine.ID] = true
	return !remote.Busy, nil
}

func (p *pool) recoverMissing(ctx context.Context, machine reservation) error {
	if err := p.confirmAbsent(ctx, machine); err != nil {
		if errors.Is(err, errPending) {
			return nil
		}
		return err
	}
	stopped, err := p.controller.host.StopIdle(ctx, machine.VM)
	if err != nil {
		return err
	}
	if stopped {
		return p.release(ctx, machine)
	}
	if err = p.rememberOwner(ctx, machine, true); err != nil {
		return err
	}
	p.verified[machine.ID] = true
	return nil
}

// A busy guest can be observed before the assignment event. Use -1 to
// exclude it from idle supply until its positive assignment ID is known.
func (p *pool) rememberOwner(ctx context.Context, machine reservation, busy bool) error {
	_, err := p.controller.state.db.ExecContext(ctx, `UPDATE reservations SET first_absent=0,
       assignment=CASE WHEN assignment=0 AND ? THEN -1 ELSE assignment END
       WHERE id=?`, busy, machine.ID)
	return err
}
