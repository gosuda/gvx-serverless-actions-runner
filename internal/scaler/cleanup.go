package scaler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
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
	// A generic 404 may come from token refresh, before any runner DELETE.
	if err != nil && !errors.Is(err, scaleset.RunnerNotFoundError) {
		s.cfg.Logger.Warn("Deregister runner failed", slog.String("runner", r.name), slog.Int64("runnerId", r.id), slog.Any("error", err))
		return err
	}
	r.removed = true
	s.cfg.Logger.Info("Runner deregistered", slog.String("runner", r.name), slog.Int64("runnerId", r.id))
	return nil
}

// A failed start or completed job may still have a live sandbox. Its
// watcher takes over deregistration on exit or shutdown.
func (s *Scaler) retire(r *runner) {
	if s.retryDeregister(s.ctx, r, r.sandbox.Done()) {
		s.stop(r)
	}
}

// The SDK returns untyped errors for exhausted 5xx responses. Retain its
// final retry decision without changing its policy or parsing response bodies.
func observeRetry(ctx context.Context, retry *atomic.Bool) context.Context {
	return scaleset.WithRequestRetry(ctx, func(cfg *scaleset.RetryConfig) {
		policy := cfg.ShouldRetry
		if policy == nil {
			policy = scaleset.DefaultShouldRetry
		}
		cfg.ShouldRetry = func(ctx context.Context, resp *http.Response, err error) (bool, error) {
			again, policyErr := policy(ctx, resp, err)
			retry.Store(again && policyErr == nil)
			return again, policyErr
		}
	})
}

// Retirement yields to the watcher on exit. Final cleanup passes a nil exit
// channel and retains the ID until success, refusal or the shared deadline.
func (s *Scaler) retryDeregister(ctx context.Context, r *runner, exit <-chan struct{}) bool {
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, time.Minute) {
		select {
		case <-exit:
			return false
		default:
		}
		var retry atomic.Bool
		err := s.deregister(observeRetry(ctx, &retry), r)
		if err == nil {
			return true
		}
		if errors.Is(err, scaleset.JobStillRunningError) || errors.Is(err, scaleset.ConflictError) ||
			errors.Is(err, scaleset.BadRequestError) || errors.Is(err, scaleset.UnauthorizedError) || errors.Is(err, scaleset.NotFoundError) {
			return false
		}
		wait := delay
		if limit, ok := errors.AsType[*scaleset.RateLimitError](err); ok {
			wait = max(wait, limit.RetryAfter)
			if limit.RetryAfter <= 0 {
				wait = time.Minute
			}
		} else if !retry.Load() && !errors.Is(err, context.DeadlineExceeded) {
			// A direct RunnerAPI may return a bare HTTP status.
			status, _, _ := strings.Cut(err.Error(), " ")
			code, _ := strconv.Atoi(status)
			if code < 500 || code >= 600 || code == http.StatusNotImplemented {
				return false
			}
		}
		select {
		case <-exit:
			return false
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	return false
}

// A sandbox can exit while the SDK is still retrying DELETE. Let the watcher
// release its slot immediately. Shutdown joins the registration task even if
// the watcher has already returned, so its result must never block the sender.
func (s *Scaler) awaitShutdownExit(r *runner) bool {
	result := make(chan bool, 1)
	s.wg.Go(func() { result <- s.finishDeregistration(r) })
	select {
	case <-r.sandbox.Done():
		return true
	case removed := <-result:
		// Both channels may be ready. Never stop a confirmed exit.
		select {
		case <-r.sandbox.Done():
			return true
		default:
		}
		if !removed {
			s.cfg.Logger.Warn("Keeping sandbox after failed deregistration", slog.String("runner", r.name), slog.Int64("runnerId", r.id))
			return false
		}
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

func (s *Scaler) finishDeregistration(r *runner) bool {
	if s.retryDeregister(s.cleanup.ctx, r, nil) {
		return true
	}
	s.cleanup.pending.Add(1)
	return false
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
