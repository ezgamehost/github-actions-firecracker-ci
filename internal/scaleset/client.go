// Package scaleset connects a runner pool to GitHub's scale set service.
package scaleset

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/actions/scaleset"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/config"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/github"
	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

// State stores ownership separately from the latest session's demand. A
// missing set has ID zero. UpdateScale must commit before returning success.
type State interface {
	LoadSet(ctx context.Context, pool string) (int64, error)
	SaveSet(ctx context.Context, pool string, id int64) error
	UpdateScale(ctx context.Context, pool string, snapshot runner.ScaleSnapshot) error
}

// Set serves a single pool. Only an established, verified session may create runners.
type Set struct {
	pool       config.Pool
	credential config.Credential
	httpClient *http.Client
	running    atomic.Bool
	active     atomic.Pointer[connection]
}

type connection struct {
	client *sdk.Client
	id     int
	digest [sha256.Size]byte
}

var (
	errOwnership = errors.New("scale set does not match persisted ownership and pool settings")
	errRotated   = errors.New("scale set credential changed")
	errOffline   = errors.New("no active scale set session")
	errState     = errors.New("cannot establish durable scale set state")
	errScope     = errors.New("cannot verify GitHub scope: check numeric IDs and metadata access")
)

// New prepares an adapter without creating any remote resources.
func New(pool config.Pool, credential config.Credential, httpClient *http.Client) (*Set, error) {
	if pool.Name == "" || pool.MaxRunners <= 0 || pool.MaxRunners > math.MaxInt32 ||
		pool.RunnerGroupID <= 0 || pool.RunnerGroupID > math.MaxInt ||
		(pool.Repository == nil) == (pool.Organization == nil) {
		return nil, errors.New("invalid scale set pool")
	}
	if (credential.App == nil) == (credential.PATFile == "") {
		return nil, errors.New("expected one scale set credential")
	}

	client := http.Client{}
	if httpClient != nil {
		client = *httpClient
	}
	// The SDK extends this timeout for long polls. Never replay JIT requests on redirects.
	if client.Timeout <= 0 {
		client.Timeout = 30 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	set := &Set{pool: pool, credential: credential, httpClient: &client}
	if _, err := set.connect(); err != nil {
		return nil, err
	}
	return set, nil
}

func (s *Set) secret() ([]byte, error) {
	path := s.credential.PATFile
	if app := s.credential.App; app != nil {
		path = app.PrivateKeyFile
	}
	value, err := config.ReadSecret(path)
	if err != nil || len(value) == 0 {
		return nil, errors.New("cannot read scale set credential")
	}
	return value, nil
}

func (s *Set) connect() (*connection, error) {
	secret, err := s.secret()
	if err != nil {
		return nil, err
	}

	scope := "https://github.com/"
	if s.pool.Repository != nil {
		scope += s.pool.Repository.Name
	} else {
		scope += s.pool.Organization.Name
	}
	client, err := s.newClient(scope, string(secret))
	if err != nil {
		return nil, errors.New("invalid scale set scope or credentials")
	}
	return &connection{client: client, digest: sha256.Sum256(secret)}, nil
}

func (s *Set) newClient(scope, secret string) (*sdk.Client, error) {
	// Reconnect at session boundaries. Replaying a create after an ambiguous
	// response can leave a second runner or set without a local reservation.
	options := []sdk.HTTPOption{sdk.WithHTTPClient(s.httpClient), sdk.WithRetry(sdk.RetryConfig{})}
	info := sdk.SystemInfo{System: "firecracker-ci"}
	if app := s.credential.App; app != nil {
		return sdk.NewClientWithGitHubApp(sdk.ClientWithGitHubAppConfig{
			GitHubConfigURL: scope,
			SystemInfo:      info,
			GitHubAppAuth: sdk.GitHubAppAuth{
				ClientID:       app.ClientID,
				InstallationID: app.InstallationID,
				PrivateKey:     secret,
			},
		}, options...)
	}
	return sdk.NewClientWithPersonalAccessToken(sdk.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     scope,
		SystemInfo:          info,
		PersonalAccessToken: strings.TrimSpace(secret),
	}, options...)
}

func (s *Set) current() (*connection, error) {
	conn := s.active.Load()
	if conn == nil {
		return nil, errOffline
	}
	secret, err := s.secret()
	if err != nil {
		return nil, err
	}
	if conn.digest != sha256.Sum256(secret) {
		return nil, errRotated
	}
	return conn, nil
}

func (s *Set) resolve(ctx context.Context, state State, conn *connection) error {
	name := s.pool.Name
	knownID, err := state.LoadSet(ctx, name)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("%w: load ownership: %v", errState, err)
	}

	// The SDK addresses scopes by name. Verify immutable IDs before every
	// exchange, even after a reconnect or credential rotation.
	api, err := github.NewClient(s.credential, s.httpClient)
	if err != nil {
		return errScope
	}
	if _, err := api.Resolve(ctx, s.pool); err != nil {
		return errScope
	}

	group := int(s.pool.RunnerGroupID)
	remote, err := conn.client.GetRunnerScaleSet(ctx, group, name)
	if err != nil {
		return err
	}
	if remote != nil {
		if int64(remote.ID) != knownID || !s.matches(remote) {
			return errOwnership
		}
		conn.id = remote.ID
		return nil
	}
	if knownID != 0 {
		return errOwnership
	}

	created, err := conn.client.CreateRunnerScaleSet(ctx, &sdk.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: group,
	})
	if err != nil {
		return err
	}
	if !s.matches(created) {
		return errOwnership
	}
	// A shutdown between the create and this write must preserve ownership.
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := state.SaveSet(saveCtx, name, int64(created.ID)); err != nil {
		return fmt.Errorf("%w: save ID %d: %v", errState, created.ID, err)
	}
	conn.id = created.ID
	return nil
}

func (s *Set) matches(remote *sdk.RunnerScaleSet) bool {
	return remote.ID > 0 && remote.Name == s.pool.Name &&
		int64(remote.RunnerGroupID) == s.pool.RunnerGroupID &&
		len(remote.Labels) == 1 && strings.EqualFold(remote.Labels[0].Name, s.pool.Name)
}
