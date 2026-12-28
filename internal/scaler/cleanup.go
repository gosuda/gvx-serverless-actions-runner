package scaler

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

// ShutdownTimeout leaves 15 seconds of the controller's 90-second grace period.
const ShutdownTimeout = 75 * time.Second

type cleanup struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	stopping chan struct{}
	pending  atomic.Int64
}

func newCleanup(run context.Context) *cleanup {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(run))
	return &cleanup{ctx: ctx, cancel: cancel, stopping: make(chan struct{})}
}

// A successful idle scale-down and a simultaneous sandbox exit share the
// same registration. Keep a refusal retryable when the job eventually exits.
func (s *Scaler) deregister(ctx context.Context, r *runner) error {
	if r.id == 0 {
		return nil
	}
	select {
	case r.removeGate <- struct{}{}:
		defer func() { <-r.removeGate }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.cleanup.ctx.Done():
		return context.Cause(s.cleanup.ctx)
	}
	if r.removed {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, ShutdownTimeout)
	defer cancel()
	stop := context.AfterFunc(s.cleanup.ctx, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.cfg.API.RemoveRunner(ctx, r.id)
	missing := errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError)
	if err != nil && (!missing || errors.Is(err, scaleset.JobStillRunningError)) {
		s.cfg.Logger.Warn("Deregister runner failed", slog.String("runner", r.name), slog.Int64("runnerId", r.id), slog.Any("error", err))
		return err
	}
	r.removed = true
	s.cfg.Logger.Info("Runner deregistered", slog.String("runner", r.name), slog.Int64("runnerId", r.id))
	return nil
}

// Retire a partial start or a runner that outlived its completed job. The
// client returns untyped errors for 5xx responses. Back off on such failures,
// but never stop a sandbox until the registration is known to be gone.
func (s *Scaler) retire(r *runner) {
	for delay := time.Second; s.ctx.Err() == nil; delay = min(2*delay, time.Minute) {
		select {
		case <-r.sandbox.Done():
			return
		default:
		}
		err := s.deregister(s.ctx, r)
		if err == nil {
			s.stop(r)
			return
		}
		if errors.Is(err, scaleset.JobStillRunningError) || errors.Is(err, scaleset.ConflictError) ||
			errors.Is(err, scaleset.BadRequestError) || errors.Is(err, scaleset.UnauthorizedError) {
			return
		}
		wait := delay
		if limit, ok := errors.AsType[*scaleset.RateLimitError](err); ok {
			wait = max(wait, limit.RetryAfter)
			if limit.RetryAfter <= 0 {
				wait = time.Minute
			}
		}
		select {
		case <-r.sandbox.Done():
			return
		case <-s.ctx.Done():
			return // the shutdown watcher takes over
		case <-time.After(wait):
		}
	}
}

// One watcher owns each runner until exit or shutdown. GitHub can refuse
// deregistration when an apparently idle runner has just accepted a job.
func (s *Scaler) awaitExit(r *runner) bool {
	select {
	case <-r.sandbox.Done():
		return true
	case <-s.cleanup.stopping:
	}
	if err := s.deregister(s.cleanup.ctx, r); err != nil {
		s.cleanup.pending.Add(1)
		s.cfg.Logger.Warn("Keeping sandbox after failed deregistration", slog.String("runner", r.name), slog.Any("reason", err))
		return false
	}
	s.stop(r)
	select {
	case <-r.sandbox.Done():
		return true
	case <-s.cleanup.ctx.Done():
		s.cleanup.pending.Add(1)
		s.cfg.Logger.Warn("Sandbox exit unconfirmed", slog.String("runner", r.name), slog.Any("reason", context.Cause(s.cleanup.ctx)))
		return false
	}
}

func (s *Scaler) stop(r *runner) {
	r.stopOnce.Do(func() {
		// Local process groups have a SIGTERM grace period. Clip that wait
		// to the controller budget even if --stop-timeout is much longer.
		if h, ok := r.sandbox.(interface{ StopContext(context.Context) }); ok {
			h.StopContext(s.cleanup.ctx)
		} else {
			r.sandbox.Stop()
		}
	})
}

func (s *Scaler) removeExited(r *runner) {
	if err := s.deregister(s.cleanup.ctx, r); err != nil && s.ctx.Err() != nil {
		s.cleanup.pending.Add(1)
	}
}

// Recovered Pods occupy slots but may be busy. There is no trusted GitHub
// registration for these Pods, so only observe them.
func (s *Scaler) watchExisting(sb Sandbox) {
	select {
	case <-s.cleanup.stopping:
		return
	case <-sb.Done():
		s.mu.Lock()
		s.existing--
		s.mu.Unlock()
		s.reconcile(s.ctx)
	}
}

// Shutdown prevents new starts, then asks each watcher to finish within a
// common deadline. An in-flight start may hand over its handle after cancel.
func (s *Scaler) Shutdown(ctx context.Context) {
	s.shutdown.Do(func() { s.finishCleanup(ctx) })
}

func (s *Scaler) finishCleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, ShutdownTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { s.cleanup.cancel(context.Cause(ctx)) })
	defer stop()
	defer s.cleanup.cancel(nil)
	s.mu.Lock()
	s.cancel()
	running := s.reconciling
	close(s.cleanup.stopping)
	s.mu.Unlock()

	if running != nil {
		<-running
	}
	s.wg.Wait()
	if pending := s.cleanup.pending.Load(); pending > 0 {
		reason := "deregistration failed"
		if ctx.Err() != nil {
			reason = context.Cause(ctx).Error()
		}
		s.cfg.Logger.Warn("Runner cleanup incomplete", slog.Int64("pending", pending), slog.String("reason", reason))
	}
}
