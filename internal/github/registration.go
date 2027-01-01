package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

type registrar struct {
	client *Client
	pool   config.Pool
}

func (c *Client) Registrar(pool config.Pool) runner.Registrar {
	return &registrar{client: c, pool: pool}
}

// Recheck the target immediately before registration or cleanup. A path can
// be reused by a different repository or organization after a rename.
func (r *registrar) request(ctx context.Context, method string) (request, error) {
	access := grant{write: method != http.MethodGet}
	var prefix string
	if repo := r.pool.Repository; repo != nil {
		if err := r.client.verifyRepository(ctx, configuredRepository(repo)); err != nil {
			return request{}, err
		}
		access.repositoryID = repo.ID
		access.permission = "administration"
		prefix = "/repos/" + repo.Name
	} else {
		if err := r.client.verifyOrganization(ctx, r.pool.Organization); err != nil {
			return request{}, err
		}
		access.permission = "organization_self_hosted_runners"
		prefix = "/orgs/" + r.pool.Organization.Name
	}
	return request{method: method, path: prefix + "/actions/runners", access: access}, nil
}

type remoteRunner struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Busy *bool  `json:"busy"`
}

type jitResponse struct {
	Runner  remoteRunner `json:"runner"`
	Encoded string       `json:"encoded_jit_config"`
}

func (r *registrar) Register(ctx context.Context, name string) (runner.Registration, error) {
	req, err := r.request(ctx, http.MethodPost)
	if err != nil {
		return runner.Registration{}, err
	}
	req.path += "/generate-jitconfig"
	req.body = map[string]any{
		"name":            name,
		"runner_group_id": r.pool.RunnerGroupID,
		"labels":          r.pool.Labels,
	}

	var data jitResponse
	if _, err := r.client.do(ctx, req, &data); err != nil {
		return runner.Registration{}, err
	}
	if data.Runner.ID < 1 || data.Runner.Name != name || data.Encoded == "" {
		return runner.Registration{}, errors.New("invalid JIT configuration for reserved runner")
	}
	return runner.Registration{ID: data.Runner.ID, Encoded: data.Encoded}, nil
}

type runnerPage struct {
	Count   int            `json:"total_count"`
	Runners []remoteRunner `json:"runners"`
}

// A truncated or malformed list is never evidence that a reservation is gone.
func (r *registrar) list(ctx context.Context, name string, visit func(remoteRunner) error) error {
	req, err := r.request(ctx, http.MethodGet)
	if err != nil {
		return err
	}
	if name != "" {
		req.path += "?name=" + url.QueryEscape(name)
	}

	var expected int
	seen := make(map[int64]bool)
	err = pages(ctx, r.client, req, func(chunk runnerPage) error {
		if chunk.Runners == nil {
			return errors.New("missing GitHub runner list")
		}
		expected = max(expected, chunk.Count)
		for _, remote := range chunk.Runners {
			if remote.ID < 1 || remote.Name == "" || seen[remote.ID] {
				return errors.New("invalid GitHub runner identity")
			}
			seen[remote.ID] = true
			if err := visit(remote); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && len(seen) < expected {
		return errors.New("incomplete GitHub runner list")
	}
	return err
}

func (r *registrar) Find(ctx context.Context, name string) (runner.Remote, error) {
	var result runner.Remote
	err := r.list(ctx, name, func(remote remoteRunner) error {
		if remote.Name != name {
			return nil
		}
		if remote.Busy == nil || result.ID != 0 {
			return errors.New("cannot verify runner identity or availability")
		}
		result = runner.Remote{ID: remote.ID, Name: remote.Name, Busy: *remote.Busy}
		return nil
	})
	if err != nil {
		return runner.Remote{}, err
	}
	return result, nil
}

func (r *registrar) Remove(ctx context.Context, id int64) error {
	req, err := r.request(ctx, http.MethodDelete)
	if err != nil {
		return err
	}
	req.path += fmt.Sprintf("/%d", id)
	_, err = r.client.do(ctx, req, nil)
	if !errors.Is(err, statusError{http.MethodDelete, http.StatusNotFound}) {
		return err
	}
	// GitHub can also return 404 for insufficient access. Only an authorized
	// list of this scope can confirm that a runner was already removed.
	return r.list(ctx, "", func(remote remoteRunner) error {
		if remote.ID == id {
			return errors.New("GitHub runner still registered after deletion")
		}
		return nil
	})
}
