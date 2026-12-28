package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset/listener"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

type stalledSession struct{ listener.Client }

func (stalledSession) DeleteMessage(ctx context.Context, id int) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestSessionAndCleanupShareSignalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run, stop := context.WithCancel(t.Context())
		cleanup, finish := cleanupContext(run)
		defer finish()
		session := boundedSession{stalledSession{}, cleanup}
		sc := scaler.New(run, scaler.Config{})
		join := shutdownOnCancel(run, cleanup, sc)
		time.Sleep(time.Hour)
		start := time.Now()
		stop()
		join()
		if time.Since(start) != 0 {
			t.Fatal("runner shutdown waited for the message session")
		}
		time.Sleep(10 * time.Second)
		if cleanup.Err() != nil {
			t.Fatal("shutdown inherited run cancellation")
		}
		if err := session.DeleteMessage(context.WithoutCancel(run), 1); err == nil {
			t.Fatal("acknowledgement escaped shutdown")
		}
		if d := time.Since(start); d != 75*time.Second {
			t.Fatalf("cleanup budget from signal = %s, want 75s", d)
		}
	})
}
