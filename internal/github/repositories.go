package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

type repository struct {
	ID         int64  `json:"id"`
	FullName   string `json:"full_name"`
	Private    bool   `json:"private"`
	Visibility string `json:"visibility"`
	Owner      struct {
		ID int64 `json:"id"`
	} `json:"owner"`
}

var fullName = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`)

// Resolve verifies the configured scope before discovering any workflow jobs.
func (c *Client) Resolve(ctx context.Context, pool config.Pool) ([]runner.Repository, error) {
	if pool.Repository != nil {
		repo := configuredRepository(pool.Repository)
		if err := c.verifyRepository(ctx, repo); err != nil {
			return nil, err
		}
		return []runner.Repository{repo}, nil
	}
	if err := c.verifyOrganization(ctx, pool.Organization); err != nil {
		return nil, err
	}
	if pool.Source == config.ScaleSetSource {
		return nil, nil
	}
	return c.allowedRepositories(ctx, pool)
}

func (c *Client) verifyRepository(ctx context.Context, repo runner.Repository) error {
	var result repository
	_, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   "/repos/" + repo.Name,
		access: grant{repositoryID: repo.ID},
		cache:  true,
	}, &result)
	if err != nil {
		return err
	}
	if result.ID != repo.ID || result.Owner.ID != repo.OwnerID || !result.isPrivate() ||
		!strings.EqualFold(result.FullName, repo.Name) {
		return fmt.Errorf("repository %s no longer matches configured private scope", repo.Name)
	}
	return nil
}

func (c *Client) verifyOrganization(ctx context.Context, org *config.Organization) error {
	var result struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	_, err := c.do(
		ctx,
		request{method: http.MethodGet, path: "/orgs/" + org.Name, cache: true},
		&result,
	)
	if err != nil {
		return err
	}
	if result.ID != org.ID || !strings.EqualFold(result.Login, org.Name) {
		return fmt.Errorf("organization %s no longer matches configured scope", org.Name)
	}
	return nil
}

func (c *Client) allowedRepositories(
	ctx context.Context,
	pool config.Pool,
) ([]runner.Repository, error) {
	remaining := make(map[int64]bool)
	for _, id := range pool.RepositoryIDs {
		remaining[id] = true
	}
	org := pool.Organization
	req := request{
		method: http.MethodGet,
		path:   "/orgs/" + org.Name + "/repos?type=private",
		cache:  true,
	}

	var result []runner.Repository
	err := pages(ctx, c, req, func(repos []repository) error {
		for _, repo := range repos {
			if !remaining[repo.ID] {
				continue
			}
			if !repo.allowed(org) {
				return fmt.Errorf("repository %d outside private scope of %s", repo.ID, org.Name)
			}
			delete(remaining, repo.ID)
			result = append(result, runner.Repository{
				ID:      repo.ID,
				OwnerID: org.ID,
				Name:    repo.FullName,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(remaining) != 0 {
		return nil, errors.New("one or more configured private repositories are inaccessible")
	}
	return result, nil
}

func (r repository) isPrivate() bool {
	return r.Private && (r.Visibility == "" || r.Visibility == "private")
}

func (r repository) allowed(org *config.Organization) bool {
	owner, name, _ := strings.Cut(r.FullName, "/")
	return r.isPrivate() && org.ID == r.Owner.ID && strings.EqualFold(org.Name, owner) &&
		fullName.MatchString(r.FullName) && name != "." && name != ".."
}

func configuredRepository(repo *config.Repository) runner.Repository {
	return runner.Repository{ID: repo.ID, OwnerID: repo.OwnerID, Name: repo.Name}
}
