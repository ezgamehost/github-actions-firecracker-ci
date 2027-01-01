package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

// Receive runs after the HTTP layer has authenticated the exact request bytes.
func (c *Controller) Receive(ctx context.Context, delivery Delivery) error {
	affected := c.recipients(delivery)
	if len(affected) == 0 {
		return nil
	}
	err := c.state.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.Exec(`INSERT OR IGNORE INTO deliveries(hook,delivery) VALUES(?,?)`,
			delivery.Hook, delivery.ID)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return err
		}
		for _, p := range affected {
			if err = p.record(tx, delivery.Job, false, 0); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range affected {
		p.wake()
	}
	return nil
}

func (c *Controller) recipients(delivery Delivery) []*pool {
	var affected []*pool
	for _, p := range c.pools {
		if p.accepts(delivery) {
			affected = append(affected, p)
		}
	}
	return affected
}

func (p *pool) accepts(delivery Delivery) bool {
	if p.cfg.Source != config.WebhookSource || p.cfg.Hook != delivery.Hook ||
		p.installationID != delivery.InstallationID {
		return false
	}
	if repo := p.cfg.Repository; repo != nil {
		return repo.ID == delivery.Job.RepositoryID && repo.OwnerID == delivery.OwnerID
	}
	return p.cfg.Organization.ID == delivery.OwnerID &&
		slices.Contains(p.cfg.RepositoryIDs, delivery.Job.RepositoryID)
}

func (p *pool) matches(labels []string) bool {
	selected := false
	for _, label := range labels {
		label = strings.ToLower(label)
		if label == p.cfg.Name {
			selected = true
		}
		if !p.labels[label] {
			return false
		}
	}
	return selected
}

// Only a REST observation can requeue a job already in progress. Completed
// jobs stay terminal even if an older scan finishes after their webhook.
const upsertJob = `
    INSERT INTO jobs(pool, repository, job_id, run_id, attempt, status, runner_id, verified)
    VALUES (?, ?, ?, ?, ?, ?, ?, ?)
    ON CONFLICT(pool, repository, job_id) DO UPDATE SET
        status = excluded.status,
        runner_id = excluded.runner_id,
        verified = excluded.verified,
        revision = jobs.revision + 1,
        updated = unixepoch()
    WHERE jobs.status <> 'completed'
      AND ((excluded.verified AND jobs.revision = ?)
           OR (NOT excluded.verified AND (jobs.status IN ('waiting', 'unavailable')
               OR excluded.status IN ('completed', 'in_progress'))))`

func (p *pool) record(tx *sql.Tx, job Job, verified bool, revision int64) error {
	// A runner can take another eligible job even if the job lacks our selector.
	if job.RunnerID > 0 && (job.Status == "in_progress" || job.Status == "completed") {
		assignment := Assignment{RunnerID: job.RunnerID, RequestID: job.ID}
		if err := markAssignment(
			tx,
			p.cfg.Name,
			assignment,
			job.Status == "completed",
		); err != nil {
			return err
		}
	}
	if !p.matches(job.Labels) {
		return p.unselected(tx, job, verified, revision)
	}
	_, err := tx.Exec(upsertJob, p.cfg.Name, job.RepositoryID, job.ID, job.RunID,
		job.RunAttempt, job.Status, job.RunnerID, verified, revision)
	return err
}

// A terminal event may omit the original labels. Retain the terminal state
// for tracked jobs without storing every unrelated job in the repository.
func (p *pool) unselected(tx *sql.Tx, job Job, verified bool, revision int64) error {
	if job.Status == "completed" || job.Status == "in_progress" {
		const update = `
            UPDATE jobs SET status = ?, runner_id = ?, updated = unixepoch(), revision = revision+1
            WHERE pool = ? AND repository = ? AND job_id = ? AND status <> 'completed'
                AND (NOT ? OR revision = ?)`
		_, err := tx.Exec(
			update,
			job.Status,
			job.RunnerID,
			p.cfg.Name,
			job.RepositoryID,
			job.ID,
			verified,
			revision,
		)
		return err
	}
	if !verified {
		return nil
	}
	const forget = `
        DELETE FROM jobs WHERE pool = ? AND repository = ? AND job_id = ?
        AND status <> 'completed' AND revision = ?`
	_, err := tx.Exec(forget, p.cfg.Name, job.RepositoryID, job.ID, revision)
	return err
}

func markAssignment(tx *sql.Tx, name string, assignment Assignment, finished bool) error {
	if assignment.RequestID <= 0 || assignment.RunnerID <= 0 {
		return nil
	}
	const update = `
        UPDATE reservations SET assignment = ?1, finished = max(finished, ?2)
        WHERE pool = ?3 AND runner_id = ?4 AND assignment IN (-1, 0, ?1)`
	_, err := tx.Exec(update, assignment.RequestID, finished, name, assignment.RunnerID)
	return err
}

func (c *Controller) LoadSet(ctx context.Context, name string) (int64, error) {
	var id int64
	err := c.state.db.QueryRowContext(ctx, "SELECT set_id FROM pools WHERE name=?", name).Scan(&id)
	return id, err
}

func (c *Controller) SaveSet(ctx context.Context, name string, id int64) error {
	if id <= 0 {
		return errors.New("invalid scale set ID")
	}
	result, err := c.state.db.ExecContext(ctx,
		"UPDATE pools SET set_id=? WHERE name=? AND set_id IN (0,?)", id, name, id)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return fmt.Errorf("cannot replace scale set for pool %q", name)
	}
	return nil
}

// UpdateScale commits assignments together with the latest absolute count before acknowledgement.
func (c *Controller) UpdateScale(ctx context.Context, name string, snapshot ScaleSnapshot) error {
	target := c.pools[name]
	if target == nil || target.cfg.Source != config.ScaleSetSource || snapshot.Assigned < 0 {
		return fmt.Errorf("invalid scale set snapshot for %q", name)
	}
	err := c.state.write(ctx, func(tx *sql.Tx) error {
		const update = `
            UPDATE pools SET online = ?1, assigned = ?2,
                generation = generation + (online AND NOT ?1)
            WHERE name = ?3`
		if _, err := tx.Exec(update, snapshot.Online, snapshot.Assigned, name); err != nil {
			return err
		}
		return snapshot.applyAssignments(tx, name)
	})
	if !snapshot.Online {
		target.handshakes.Range(func(_, cancel any) bool {
			cancel.(context.CancelFunc)()
			return true
		})
	}
	if err == nil {
		target.wake()
	}
	return err
}

func (snapshot ScaleSnapshot) applyAssignments(tx *sql.Tx, name string) error {
	for _, started := range snapshot.Started {
		if err := markAssignment(tx, name, started, false); err != nil {
			return err
		}
	}
	for _, done := range snapshot.Completed {
		if err := markAssignment(tx, name, done, true); err != nil {
			return err
		}
	}
	return nil
}
