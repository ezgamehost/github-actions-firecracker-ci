package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
)

func (p *pool) refreshScope(ctx context.Context) error {
	repos, err := p.backend.API.Resolve(ctx, p.cfg)
	if err != nil {
		return err
	}
	current := make(map[int64]Repository)
	for _, repo := range repos {
		current[repo.ID] = repo
	}
	p.repos = current
	p.verified = make(map[string]bool)
	return nil
}

// Take the tracked IDs before the scan so an arriving webhook cannot make a
// partial list look like evidence of cancellation.
func (p *pool) scan(ctx context.Context) error {
	for _, repo := range p.repos {
		if err := p.scanRepository(ctx, repo); err != nil {
			return err
		}
	}
	return nil
}

func (p *pool) scanRepository(ctx context.Context, repo Repository) error {
	tracked, err := p.tracked(ctx, repo.ID)
	if err != nil {
		return err
	}
	jobs, err := p.discover(ctx, repo)
	if err != nil {
		return err
	}
	if err = p.applyScan(ctx, jobs, tracked); err != nil {
		return err
	}
	for _, job := range jobs {
		delete(tracked, job.ID)
	}
	for _, ref := range tracked {
		if ref.unavailable {
			continue
		}
		if err = p.confirm(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

func (p *pool) discover(ctx context.Context, repo Repository) ([]Job, error) {
	key := fmt.Sprintf("%s/%d", p.cfg.Credential, repo.ID)
	result, err, _ := p.controller.scans.Do(key, func() (any, error) {
		return p.backend.API.Scan(ctx, repo)
	})
	if err != nil {
		return nil, err
	}
	return result.([]Job), nil
}

// A response is authoritative only if the row still has the revision
// observed before the request. The HTTP round trip never holds a DB lock.
type jobRef struct {
	repository  int64
	id          int64
	revision    int64
	unavailable bool
}

func (p *pool) tracked(ctx context.Context, repoID int64) (map[int64]jobRef, error) {
	const query = `
        SELECT job_id, revision, status='unavailable'
        FROM jobs WHERE pool=? AND repository=? AND status<>'completed'`
	rows, err := p.controller.state.db.QueryContext(ctx, query, p.cfg.Name, repoID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	tracked := make(map[int64]jobRef)
	for rows.Next() {
		ref := jobRef{repository: repoID}
		if err = rows.Scan(&ref.id, &ref.revision, &ref.unavailable); err != nil {
			return nil, err
		}
		tracked[ref.id] = ref
	}
	return tracked, rows.Err()
}

func (p *pool) applyScan(ctx context.Context, jobs []Job, tracked map[int64]jobRef) error {
	return p.controller.state.write(ctx, func(tx *sql.Tx) error {
		for _, job := range jobs {
			if err := p.record(tx, job, true, tracked[job.ID].revision); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *pool) confirm(ctx context.Context, ref jobRef) error {
	repo, ok := p.repos[ref.repository]
	if !ok {
		return fmt.Errorf("repository %d is outside discovery scope", ref.repository)
	}
	job, err := p.backend.API.Job(ctx, repo, ref.id)
	if errors.Is(err, ErrJobUnavailable) {
		// Loss of visibility does not prove completion. A later active-run
		// listing or delivery can restore demand for this one job.
		const query = `
            UPDATE jobs SET status='unavailable', verified=0,
                revision=revision+1, updated=unixepoch()
            WHERE pool=? AND repository=? AND job_id=? AND revision=? AND status<>'completed'`
		_, err = p.controller.state.db.ExecContext(ctx, query, p.cfg.Name, ref.repository,
			ref.id, ref.revision)
		p.log.Warn("job no longer visible", "repository", ref.repository, "job", ref.id)
		return err
	}
	if err != nil {
		return err
	}
	return p.controller.state.write(ctx, func(tx *sql.Tx) error {
		return p.record(tx, job, true, ref.revision)
	})
}

func (p *pool) interval() time.Duration {
	if p.cfg.Source == config.PollSource {
		return p.cfg.PollInterval
	}
	return 5 * time.Minute
}
