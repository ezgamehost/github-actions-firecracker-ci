package runner

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

type reservation struct {
	VM
	registering bool
	runnerID    int64
	assignment  int64
	firstAbsent int64
	changed     int64
}

func (r reservation) name() string { return "fc-" + r.ID }

// Scale sets report total demand, including the runners executing jobs.
// Regular pools match queued jobs against idle (unassigned) registrations.
const scaleCapacity = `
    SELECT online, assigned,
           (SELECT count(*) FROM reservations WHERE pool = ?1 AND registering)
    FROM pools
    WHERE name = ?1`

const queueCapacity = `
    SELECT (SELECT count(*) FROM jobs
            WHERE pool = ?1 AND status = 'queued' AND (verified OR NOT ?2)),
           (SELECT count(*) FROM reservations
            WHERE pool = ?1 AND registering AND assignment = 0)`

// A positive delta means the pool needs more runners. Only jobs confirmed
// by REST after the current batch booted can authorize a registration.
func (p *pool) delta(tx *sql.Tx, verifiedOnly bool) (int, error) {
	var target, supply int
	if p.cfg.Source == config.ScaleSetSource {
		var online bool
		row := tx.QueryRow(scaleCapacity, p.cfg.Name)
		if err := row.Scan(&online, &target, &supply); err != nil || !online {
			return 0, err
		}
		return target - supply, nil
	}
	row := tx.QueryRow(queueCapacity, p.cfg.Name, verifiedOnly)
	if err := row.Scan(&target, &supply); err != nil {
		return 0, err
	}
	return target - supply, nil
}

func (p *pool) reserve(ctx context.Context) ([]reservation, int, error) {
	var batch []reservation
	var surplus int
	err := p.controller.state.write(ctx, func(tx *sql.Tx) error {
		delta, err := p.delta(tx, false)
		if err != nil {
			return err
		}
		if delta <= 0 {
			surplus = -delta
			return nil
		}
		slots, err := p.freeSlots(tx, delta)
		if err != nil || len(slots) == 0 {
			return err
		}
		const reset = "UPDATE jobs SET verified=0 WHERE pool=? AND status='queued'"
		if _, err = tx.Exec(reset, p.cfg.Name); err != nil {
			return err
		}
		batch = make([]reservation, len(slots))
		for i := range batch {
			vm := VM{ID: strings.ToLower(rand.Text()), Slot: slots[i]}
			batch[i].VM = vm
			_, err = tx.Exec(`INSERT INTO reservations(id,pool,slot,tap,changed) VALUES(?,?,?,?,?)`,
				vm.ID, p.cfg.Name, vm.Slot, p.controller.taps[vm.Slot], time.Now().UnixNano())
			if err != nil {
				return err
			}
		}
		return nil
	})
	return batch, surplus, err
}

func (p *pool) freeSlots(tx *sql.Tx, requested int) ([]int, error) {
	rows, err := tx.Query("SELECT pool,slot FROM reservations")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	available := p.cfg.MaxRunners
	occupied := make(map[int]bool)
	for rows.Next() {
		var name string
		var slot int
		if err = rows.Scan(&name, &slot); err != nil {
			return nil, err
		}
		occupied[slot] = true
		if name == p.cfg.Name {
			available--
		}
	}
	var slots []int
	slotCount := len(p.controller.taps)
	for offset := range slotCount {
		slot := (p.nextSlot + offset) % slotCount
		if len(slots) >= min(available, requested) {
			break
		}
		if !occupied[slot] {
			slots = append(slots, slot)
		}
	}
	// Rotate the first choice so a failed TAP cannot starve a single-job pool.
	if len(slots) > 0 {
		p.nextSlot = (slots[len(slots)-1] + 1) % slotCount
	}
	return slots, rows.Err()
}

func (p *pool) reservations(ctx context.Context) ([]reservation, error) {
	const query = `
        SELECT id, slot, registering, runner_id, assignment, first_absent, changed
        FROM reservations WHERE pool = ?`
	rows, err := p.controller.state.db.QueryContext(ctx, query, p.cfg.Name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var current []reservation
	for rows.Next() {
		var item reservation
		err = rows.Scan(
			&item.ID,
			&item.Slot,
			&item.registering,
			&item.runnerID,
			&item.assignment,
			&item.firstAbsent,
			&item.changed,
		)
		if err != nil {
			return nil, err
		}
		current = append(current, item)
	}
	return current, rows.Err()
}
