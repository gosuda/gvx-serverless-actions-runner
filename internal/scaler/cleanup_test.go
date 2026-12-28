package scaler

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"slices"
	"testing"
	"testing/synctest"

	"github.com/actions/scaleset"
)

func TestShutdownDeregistersOnceRegardlessOfExitOrder(t *testing.T) {
	for _, order := range []string{"before shutdown", "during shutdown", "after stop"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				api := &fakeAPI{}
				sb := newFakeSandbox()
				var name string
				s := New(ctx, Config{MaxRunners: 1, API: api, Start: func(_ context.Context, n, _ string) (Sandbox, error) {
					name = n
					return sb, nil
				}})
				if err := s.Scale(ctx, stats(1)); err != nil {
					t.Fatal(err)
				}
				msg := stats(1)
				msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
				if err := s.Scale(ctx, msg); err != nil {
					t.Fatal(err)
				}
				cancel()
				switch order {
				case "before shutdown":
					sb.exit()
					synctest.Wait()
				case "during shutdown":
					go sb.exit()
				}
				s.Shutdown(context.Background())
				if !slices.Equal(api.removed, []int64{1}) {
					t.Fatalf("removed %v, want runner 1 exactly once", api.removed)
				}
			})
		})
	}
}

type cleanupAPI struct {
	*fakeAPI
	remove func(context.Context, int64) error
}

func (a *cleanupAPI) RemoveRunner(ctx context.Context, id int64) error { return a.remove(ctx, id) }

func TestShutdownBoundsAllCleanupAndReportsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		h := newHarness(t, 0, 2)
		h.s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		var waiting, stopped atomic.Int32
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			if ctx.Err() != nil {
				t.Error("removal inherited canceled run context")
			}
			if id == 1 {
				waiting.Add(1)
				defer waiting.Add(-1)
				<-ctx.Done()
				return ctx.Err()
			}
			return h.api.RemoveRunner(ctx, id)
		}}
		h.s.cfg.Start = func(context.Context, string, string) (Sandbox, error) {
			return &unconfirmedSandbox{newFakeSandbox(), &stopped}, nil
		}
		h.scale(t, stats(2))
		h.s.cancel()
		start := time.Now()
		h.s.Shutdown(context.Background())
		if d := time.Since(start); d != 75*time.Second {
			t.Errorf("shutdown took %v, want 75s", d)
		}
		if waiting.Load() != 0 || stopped.Load() != 1 {
			t.Errorf("waiting=%d, stopped=%d", waiting.Load(), stopped.Load())
		}
		for _, want := range []string{"pending=2", "context deadline exceeded", "Sandbox exit unconfirmed", "Deregister runner failed", "Runner deregistered"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log missing %q: %s", want, &logs)
			}
		}
	})
}

type unconfirmedSandbox struct {
	*fakeSandbox
	stops *atomic.Int32
}

func (s *unconfirmedSandbox) Stop() { s.stops.Add(1) }

func TestShutdownProtectsRefusedRunner(t *testing.T) {
	h := newHarness(t, 0, 1)
	h.api.refuse[1] = true
	h.scale(t, stats(1))
	_, sb := h.live(t)
	h.s.Shutdown(t.Context())
	if sb.stopped.Load() {
		t.Fatal("stopped a runner after a busy refusal")
	}
	if len(h.api.removed) != 0 {
		t.Fatal("removed a busy runner")
	}
}

func TestConcurrentIdleRemovalAndExitDeregisterOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		gate := make(chan struct{})
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			<-gate
			return h.api.RemoveRunner(ctx, id)
		}}
		h.scale(t, stats(1))
		_, sb := h.live(t)
		h.now = h.now.Add(time.Hour)
		go h.s.Scale(t.Context(), stats(0))
		synctest.Wait()
		sb.exit()
		synctest.Wait()
		close(gate)
		synctest.Wait()
		h.s.Shutdown(t.Context())
		if !slices.Equal(h.api.removed, []int64{1}) {
			t.Errorf("removed = %v, want [1]", h.api.removed)
		}
	})
}

func TestRecoveredSlotsRefillOncePerConfirmedExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := []*fakeSandbox{newFakeSandbox(), newFakeSandbox(), newFakeSandbox(), newFakeSandbox()}
		cfg := Config{MaxRunners: 4, API: &fakeAPI{}, Start: func(context.Context, string, string) (Sandbox, error) {
			return newFakeSandbox(), nil
		}}
		for _, sb := range previous {
			cfg.Existing = append(cfg.Existing, sb)
		}
		s := New(t.Context(), cfg)
		defer s.Shutdown(context.Background())
		if err := s.Scale(t.Context(), stats(4)); err != nil {
			t.Fatal(err)
		}
		for i, sb := range previous {
			if st := s.Stats(); st.Started != uint64(i) || st.Draining != 4-i {
				t.Fatalf("before exit %d: %+v", i, st)
			}
			sb.exit()
			synctest.Wait()
		}
		if st := s.Stats(); st.Started != 4 || st.Idle != 4 || st.Draining != 0 {
			t.Fatalf("after all exits: %+v", st)
		}
	})
}
