package github

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

type workflowRun struct {
	ID      int64 `json:"id"`
	Attempt int64 `json:"run_attempt"`
}

type workflowJob struct {
	ID         int64    `json:"id"`
	RunID      int64    `json:"run_id"`
	RunAttempt int64    `json:"run_attempt"`
	Status     string   `json:"status"`
	RunnerID   int64    `json:"runner_id"`
	Labels     []string `json:"labels"`
}

func (job workflowJob) snapshot(repoID int64) runner.Job {
	return runner.Job{
		RepositoryID: repoID,
		ID:           job.ID,
		RunID:        job.RunID,
		RunAttempt:   job.RunAttempt,
		Status:       job.Status,
		RunnerID:     job.RunnerID,
		Labels:       job.Labels,
	}
}

func actions(repo runner.Repository, path string) request {
	return request{
		method: http.MethodGet,
		path:   "/repos/" + repo.Name + "/actions/" + path,
		access: grant{repositoryID: repo.ID, permission: "actions"},
		cache:  true,
	}
}

// Job confirms a recorded job with GitHub before provisioning or retiring work.
func (c *Client) Job(ctx context.Context, repo runner.Repository, id int64) (runner.Job, error) {
	if err := c.verifyRepository(ctx, repo); err != nil {
		return runner.Job{}, err
	}

	var job workflowJob
	_, err := c.do(ctx, actions(repo, fmt.Sprintf("jobs/%d", id)), &job)
	if errors.Is(err, statusError{http.MethodGet, http.StatusNotFound}) {
		return runner.Job{}, fmt.Errorf("%w: %w", runner.ErrJobUnavailable, err)
	}
	if err != nil {
		return runner.Job{}, err
	}
	if job.ID != id || job.RunID < 1 || job.Status == "" {
		return runner.Job{}, errors.New("GitHub returned an invalid workflow job")
	}
	return job.snapshot(repo.ID), nil
}

// Scan returns a complete snapshot or an error. Missing jobs still need direct
// confirmation because runs can move between status filters during a scan.
func (c *Client) Scan(ctx context.Context, repo runner.Repository) ([]runner.Job, error) {
	if err := c.verifyRepository(ctx, repo); err != nil {
		return nil, err
	}

	runs := make(map[int64]workflowRun)
	for _, status := range []string{"queued", "in_progress", "waiting", "pending", "requested"} {
		req := actions(repo, "runs?status="+status)
		if err := c.listRuns(ctx, req, runs, window{end: -1}); err != nil {
			return nil, err
		}
	}

	var result []runner.Job
	for _, id := range slices.Sorted(maps.Keys(runs)) {
		jobs, err := c.runJobs(ctx, repo, runs[id])
		if err != nil {
			return nil, err
		}
		result = append(result, jobs...)
	}
	return result, nil
}

type window struct {
	start int64
	end   int64
}

func (w window) query() string {
	if w.end < 0 {
		return ""
	}
	start := time.Unix(w.start, 0).UTC().Format(time.RFC3339)
	end := time.Unix(w.end, 0).UTC().Format(time.RFC3339)
	return "&created=" + url.QueryEscape(start+".."+end)
}

var errRunLimit = errors.New("GitHub workflow search reached its 1000-result cap")

type runPage struct {
	Count int           `json:"total_count"`
	Runs  []workflowRun `json:"workflow_runs"`
}

func (chunk runPage) merge(runs map[int64]workflowRun) error {
	if chunk.Count >= 1000 {
		return errRunLimit
	}
	if chunk.Runs == nil {
		return errors.New("missing GitHub workflow runs")
	}
	for _, run := range chunk.Runs {
		if run.ID < 1 || run.Attempt < 1 {
			return errors.New("GitHub returned an invalid workflow run")
		}
		if run.Attempt > runs[run.ID].Attempt {
			runs[run.ID] = run
		}
	}
	return nil
}

func (c *Client) listRuns(
	ctx context.Context,
	req request,
	runs map[int64]workflowRun,
	span window,
) error {
	filtered := req
	filtered.path += span.query()
	err := pages(ctx, c, filtered, func(chunk runPage) error {
		return chunk.merge(runs)
	})
	if !errors.Is(err, errRunLimit) {
		return err
	}
	if span.end < 0 {
		span.end = time.Now().Unix()
	}
	if span.start >= span.end {
		return errRunLimit
	}

	// GitHub's created ranges include both endpoints, at second precision.
	middle := span.start + (span.end-span.start)/2
	if err := c.listRuns(ctx, req, runs, window{span.start, middle}); err != nil {
		return err
	}
	return c.listRuns(ctx, req, runs, window{middle + 1, span.end})
}

type jobPage struct {
	Jobs []workflowJob `json:"jobs"`
}

func (c *Client) runJobs(
	ctx context.Context,
	repo runner.Repository,
	run workflowRun,
) ([]runner.Job, error) {
	path := fmt.Sprintf("runs/%d/attempts/%d/jobs", run.ID, run.Attempt)
	var result []runner.Job
	err := pages(ctx, c, actions(repo, path), func(chunk jobPage) error {
		if chunk.Jobs == nil {
			return errors.New("missing GitHub workflow jobs")
		}
		for _, job := range chunk.Jobs {
			if job.RunAttempt == 0 {
				job.RunAttempt = run.Attempt
			}
			if job.ID < 1 || job.RunID != run.ID || job.RunAttempt != run.Attempt ||
				job.Status == "" {
				return errors.New("GitHub returned an invalid workflow job for this attempt")
			}
			result = append(result, job.snapshot(repo.ID))
		}
		return nil
	})
	return result, err
}
