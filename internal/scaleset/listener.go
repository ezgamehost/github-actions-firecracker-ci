package scaleset

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"time"

	sdk "github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/ezgamehost/github-actions-firecracker-ci/internal/runner"
)

// Run owns one session at a time. Disconnection invalidates the last target
// until a fresh session supplies initial statistics.
func (s *Set) Run(ctx context.Context, state State) error {
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("scale set listener is already running")
	}
	defer s.running.Store(false)

	delay := time.Second
	for ctx.Err() == nil {
		since := time.Now()
		err := s.listen(ctx, state)
		if errors.Is(err, errOwnership) || errors.Is(err, errState) {
			return fmt.Errorf("scale set %s: %w", s.pool.Name, err)
		}
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, errRotated) {
			delay = time.Second
			continue
		}
		if time.Since(since) >= time.Minute {
			delay = time.Second
		}
		s.backoff(ctx, err, delay)
		delay = min(delay*2, time.Minute)
	}
	return nil
}

func (s *Set) backoff(ctx context.Context, err error, delay time.Duration) {
	var limited *sdk.RateLimitError
	if errors.As(err, &limited) {
		delay = max(delay, limited.RetryAfter)
	}
	slog.WarnContext(ctx, "reconnecting GitHub scale set",
		"pool", s.pool.Name, "reason", reason(err), "retry_after", delay)
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
}

func (s *Set) listen(ctx context.Context, state State) (result error) {
	conn, err := s.connect()
	if err != nil {
		return err
	}
	if err := s.resolve(ctx, state, conn); err != nil {
		return err
	}
	session, err := conn.client.MessageSessionClient(ctx, conn.id, "firecracker-ci-"+rand.Text())
	if err != nil {
		return err
	}
	defer func() {
		if err := s.disconnect(ctx, state, session); err != nil {
			result = fmt.Errorf("%w: save disconnected status: %v", errState, err)
		}
	}()

	stream, err := listener.New(session, listener.Config{
		ScaleSetID: conn.id,
		MaxRunners: s.pool.MaxRunners,
	})
	if err != nil {
		return err
	}
	s.active.Store(conn)
	return stream.Run(ctx, &consumer{set: s, state: state, session: session})
}

func (s *Set) disconnect(
	ctx context.Context,
	state State,
	session *sdk.MessageSessionClient,
) error {
	s.active.Store(nil)
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := state.UpdateScale(closeCtx, s.pool.Name, runner.ScaleSnapshot{})
	if closeErr := session.Close(closeCtx); closeErr != nil {
		slog.Warn("could not close GitHub scale set session",
			"pool", s.pool.Name, "reason", reason(closeErr))
	}
	return err
}

type consumer struct {
	set      *Set
	state    State
	session  *sdk.MessageSessionClient
	assigned int
}

// Scale runs serially. The SDK only acknowledges after UpdateScale succeeds.
func (c *consumer) Scale(ctx context.Context, msg *sdk.RunnerScaleSetMessage) error {
	if _, err := c.set.current(); err != nil {
		return err
	}
	if msg == nil {
		return nil
	}
	if msg.Statistics != nil {
		c.assigned = msg.Statistics.TotalAssignedJobs
		if c.assigned < 0 {
			return errors.New("negative assignment count from GitHub")
		}
	}
	if err := c.acquire(ctx, msg.JobAvailableMessages); err != nil {
		return err
	}

	snapshot := runner.ScaleSnapshot{Online: true, Assigned: c.assigned}
	for _, job := range msg.JobStartedMessages {
		snapshot.Started = append(snapshot.Started, runner.Assignment{
			RunnerID: int64(job.RunnerID), RequestID: job.RunnerRequestID,
		})
	}
	for _, job := range msg.JobCompletedMessages {
		snapshot.Completed = append(snapshot.Completed, runner.Assignment{
			RunnerID: int64(job.RunnerID), RequestID: job.RunnerRequestID,
		})
	}
	return c.state.UpdateScale(ctx, c.set.pool.Name, snapshot)
}

func (c *consumer) acquire(ctx context.Context, jobs []*sdk.JobAvailable) error {
	free := c.set.pool.MaxRunners - c.assigned
	if free <= 0 || len(jobs) == 0 {
		return nil
	}
	var ids []int64
	for _, job := range jobs[:min(len(jobs), free)] {
		ids = append(ids, job.RunnerRequestID)
	}
	_, err := c.session.AcquireJobs(ctx, ids)
	return err
}
