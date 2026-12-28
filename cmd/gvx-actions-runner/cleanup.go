package main

import (
	"context"
	"time"

	"github.com/actions/scaleset/listener"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

// Start one budget at the signal, even if a session request is still in flight.
// Leave 15 seconds of the controller's 90-second termination grace period.
func cleanupContext(run context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(run))
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			return
		case <-run.Done():
		}
		select {
		case <-ctx.Done():
		case <-time.After(scaler.ShutdownTimeout):
			cancel(context.DeadlineExceeded)
		}
	}()
	return ctx, func() { cancel(nil); <-done }
}

// Start draining as soon as the signal arrives, even if the current session
// is still acknowledging a message. Join the cleanup before releasing the backend.
func shutdownOnCancel(run, cleanup context.Context, sc *scaler.Scaler) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(run, func() {
		defer close(done)
		sc.Shutdown(cleanup)
	})
	return func() {
		if stop() {
			sc.Shutdown(cleanup)
			return
		}
		<-done
	}
}

// The listener deliberately strips cancellation from acknowledgements. Let an
// in-flight acknowledgement finish, but charge it to the same shutdown budget.
type boundedSession struct {
	listener.Client
	cleanup context.Context
}

func (s boundedSession) DeleteMessage(_ context.Context, id int) error {
	return s.Client.DeleteMessage(s.cleanup, id)
}
