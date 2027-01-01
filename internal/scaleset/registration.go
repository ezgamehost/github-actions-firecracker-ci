package scaleset

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/actions/scaleset"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

// Register creates exactly one JIT configuration. The caller reconciles
// uncertain creation by reserved name before replacing a reservation.
func (s *Set) Register(ctx context.Context, name string) (runner.Registration, error) {
	conn, err := s.current()
	if err != nil {
		return runner.Registration{}, err
	}
	settings := &sdk.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}
	jit, err := conn.client.GenerateJitRunnerConfig(ctx, settings, conn.id)
	if err != nil {
		return runner.Registration{}, fmt.Errorf("create scale set runner: %s", reason(err))
	}
	if jit == nil || jit.EncodedJITConfig == "" || !conn.owns(jit.Runner, name) {
		return runner.Registration{}, errors.New("invalid scale set JIT response")
	}
	return runner.Registration{ID: int64(jit.Runner.ID), Encoded: jit.EncodedJITConfig}, nil
}

func (conn *connection) owns(ref *sdk.RunnerReference, name string) bool {
	return ref != nil && ref.RunnerScaleSetID == conn.id && ref.ID > 0 && ref.Name == name
}

// Find checks the remote scale set as a name alone is not proof of ownership.
func (s *Set) Find(ctx context.Context, name string) (runner.Remote, error) {
	conn, err := s.current()
	if err != nil {
		return runner.Remote{}, err
	}
	remote, err := conn.client.GetRunnerByName(ctx, name)
	if err != nil {
		return runner.Remote{}, fmt.Errorf("find scale set runner: %s", reason(err))
	}
	if remote == nil {
		return runner.Remote{}, nil
	}
	if !conn.owns(remote, name) {
		return runner.Remote{}, errOwnership
	}
	return runner.Remote{ID: int64(remote.ID), Name: remote.Name}, nil
}

// Remove relies on GitHub to reject a busy runner. The SDK's runner
// references do not carry a busy flag.
func (s *Set) Remove(ctx context.Context, id int64) error {
	conn, err := s.current()
	if err != nil {
		return err
	}
	ref, err := conn.client.GetRunner(ctx, int(id))
	if err != nil {
		return fmt.Errorf("verify scale set runner: %s", reason(err))
	}
	if ref == nil || id <= 0 || int64(ref.ID) != id || ref.RunnerScaleSetID != conn.id {
		return errOwnership
	}
	if err := conn.client.RemoveRunner(ctx, id); err != nil {
		return fmt.Errorf("remove scale set runner: %s", reason(err))
	}
	return nil
}

// SDK errors can embed response bodies and signed message URLs. Report only
// recognized failure categories to logs and the controller.
func reason(err error) string {
	var limited *sdk.RateLimitError
	switch {
	case errors.Is(err, errScope):
		return errScope.Error()
	case errors.As(err, &limited):
		return "rate limited"
	case errors.Is(err, sdk.UnauthorizedError):
		return "check GitHub authorization"
	case errors.Is(err, sdk.JobStillRunningError):
		return "runner is busy"
	case errors.Is(err, sdk.ConflictError):
		return "remote resource conflict"
	case errors.Is(err, sdk.NotFoundError):
		return "resource not found or access revoked"
	default:
		return "scale set request failed"
	}
}
