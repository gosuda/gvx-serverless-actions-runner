package scaler

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

func (h *harness) scale(t *testing.T, msg *scaleset.RunnerScaleSetMessage) {
	t.Helper()
	if err := h.s.Scale(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
}

// live returns one sandbox whose exit has not been confirmed.
func (h *harness) live(t *testing.T) (string, *fakeSandbox) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, sb := range h.started {
		select {
		case <-sb.Done():
		default:
			return name, sb
		}
	}
	t.Fatal("no live sandbox")
	return "", nil
}

func TestReplacementRespectsCapacity(t *testing.T) {
	for _, limit := range []int{1, 4} {
		t.Run(fmt.Sprintf("max=%d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, limit, limit)
				h.scale(t, stats(0))
				for i := range 100 {
					name, sb := h.live(t)
					start := stats(1)
					start.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
					h.scale(t, start)
					if st := h.s.Stats(); st.Busy != 1 || st.Idle != limit-1 || st.Draining != 0 {
						t.Fatalf("cycle %d during job: %+v", i, st)
					}
					done := stats(0)
					done.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name, Result: "canceled"}}
					h.scale(t, done)
					synctest.Wait()
					if st := h.s.Stats(); st.Idle != limit-1 || st.Busy != 0 || st.Draining != 1 || h.api.nextID != limit+i {
						t.Fatalf("cycle %d before exit: %+v, %d JIT requests", i, st, h.api.nextID)
					}

					sb.exit()
					synctest.Wait()
					if st := h.s.Stats(); st.Idle != limit || st.Draining != 0 || h.api.nextID != limit+i+1 {
						t.Fatalf("cycle %d after exit: %+v, %d JIT requests", i, st, h.api.nextID)
					}
				}
			})
		})
	}
}

func TestOverlappingScaleDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		release := make(chan struct{})
		start := h.s.cfg.Start
		h.s.cfg.Start = func(ctx context.Context, name, jit string) (Sandbox, error) {
			<-release
			return start(ctx, name, jit)
		}
		for range 10 {
			go h.s.Scale(t.Context(), stats(1))
		}
		synctest.Wait()
		calls := h.api.nextID
		close(release)
		synctest.Wait()
		if calls != 1 || h.active() != 1 {
			t.Fatalf("started %d JIT requests, %d active runners for one slot", calls, h.active())
		}
	})
}

// A stop request can return before the resource actually disappears.
type delayedSandbox struct{ *fakeSandbox }

func (s *delayedSandbox) Stop() { s.stopped.Store(true) }

func (h *harness) failFirstStart(sb Sandbox) {
	start := h.s.cfg.Start
	var failed atomic.Bool
	h.s.cfg.Start = func(ctx context.Context, name, jit string) (Sandbox, error) {
		if !failed.Swap(true) {
			return sb, errors.New("start failed")
		}
		return start(ctx, name, jit)
	}
}

func TestPartialStartKeepsSlotUntilDone(t *testing.T) {
	for _, limit := range []int{1, 4} {
		t.Run(fmt.Sprintf("max=%d", limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, limit)
				partial := &delayedSandbox{newFakeSandbox()}
				defer partial.exit()
				h.failFirstStart(partial)
				h.scale(t, stats(limit))
				synctest.Wait()
				if st := h.s.Stats(); st.Failed != 1 || st.Draining != 1 || st.Idle != limit-1 || !partial.stopped.Load() || h.api.nextID != limit {
					t.Fatalf("during cleanup: %+v, stop=%t, JIT requests=%d", st, partial.stopped.Load(), h.api.nextID)
				}
				h.scale(t, nil)
				if h.api.nextID != limit {
					t.Fatal("reused a slot before cleanup finished")
				}
				partial.exit()
				synctest.Wait()
				if st := h.s.Stats(); st.Draining != 0 || st.Idle != limit || st.Started != uint64(limit) || h.api.nextID != limit+1 {
					t.Fatalf("after cleanup: %+v, JIT requests=%d", st, h.api.nextID)
				}
			})
		})
	}
}

func TestShutdownBlocksReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 1, 1)
		h.scale(t, stats(0))
		h.s.Shutdown(t.Context())
		h.scale(t, nil)
		synctest.Sleep(10 * time.Minute)
		if h.api.nextID != 1 || h.active() != 0 {
			t.Fatalf("after shutdown: %+v, JIT requests=%d", h.s.Stats(), h.api.nextID)
		}
	})
}

type delayedAPI struct {
	*fakeAPI
	release chan struct{}
}

func (a *delayedAPI) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, setID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	jit, err := a.fakeAPI.GenerateJitRunnerConfig(ctx, setting, setID)
	<-a.release
	return jit, err
}

func TestRecheckBeforeStartingSandbox(t *testing.T) {
	for _, change := range []string{"no demand", "canceled", "shutdown"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 4)
				api := &delayedAPI{h.api, make(chan struct{})}
				h.s.cfg.API = api
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go h.s.Scale(ctx, stats(4))
				synctest.Wait()
				switch change {
				case "no demand":
					h.scale(t, stats(0))
				case "canceled":
					cancel()
				case "shutdown":
					go h.s.Shutdown(t.Context())
				}
				synctest.Wait()
				close(api.release)
				synctest.Wait()
				if st := h.s.Stats(); st.Started != 0 || h.api.nextID != 1 {
					t.Fatalf("started despite %s: %+v, JIT requests=%d", change, st, h.api.nextID)
				}
			})
		})
	}
}

func TestShutdownWaitsForLateStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 4)
		release := make(chan struct{})
		sb := newFakeSandbox()
		h.s.cfg.Start = func(context.Context, string, string) (Sandbox, error) {
			<-release
			return sb, nil
		}
		go h.s.Scale(t.Context(), stats(4))
		synctest.Wait()
		returned := false
		go func() {
			h.s.Shutdown(t.Context())
			returned = true
		}()
		synctest.Wait()
		if returned {
			t.Error("shutdown returned with start still pending")
		}
		close(release)
		synctest.Wait()
		if !returned || !sb.stopped.Load() || h.api.nextID != 1 || h.active() != 0 {
			t.Errorf("late sandbox: stopped=%t, shutdown returned=%t, JIT requests=%d, stats=%+v", sb.stopped.Load(), returned, h.api.nextID, h.s.Stats())
		}
	})
}

func TestDrainUsesCapacityButDoesNotSatisfyDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 1, 2)
		h.scale(t, stats(0))
		name, sb := h.live(t)
		done := stats(0)
		done.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name}}
		h.scale(t, done)
		if st := h.s.Stats(); st.Idle != 1 || st.Draining != 1 || st.Started != 2 {
			t.Fatalf("while draining with spare capacity: %+v", st)
		}
		sb.exit()
		synctest.Wait()
		if st := h.s.Stats(); st.Idle != 1 || st.Draining != 0 || st.Started != 2 {
			t.Fatalf("after old runner exited: %+v", st)
		}
	})
}

func TestRetryUsesCurrentDemand(t *testing.T) {
	for _, change := range []string{"retry", "no demand", "controller canceled", "shutdown"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 1)
				h.s.cfg.Now = time.Now
				h.failFirstStart(nil)
				h.scale(t, stats(1))
				synctest.Wait()
				switch change {
				case "no demand":
					h.scale(t, stats(0))
				case "controller canceled":
					h.s.cancel()
				case "shutdown":
					h.s.Shutdown(t.Context())
				}
				synctest.Sleep(10 * time.Minute)
				want := 0
				if change == "retry" {
					want = 1
				}
				if st := h.s.Stats(); st.Failed != 1 || st.Draining != 0 || st.Idle != want || h.api.nextID != 1+want {
					t.Fatalf("after retry: %+v, JIT requests=%d", st, h.api.nextID)
				}
			})
		})
	}
}

type canceledJIT struct {
	*fakeAPI
	requests atomic.Int32
}

func (a *canceledJIT) GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, setID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if a.requests.Add(1) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return a.fakeAPI.GenerateJitRunnerConfig(ctx, setting, setID)
}

func TestCanceledJITDoesNotTriggerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		h.s.cfg.Now = time.Now
		api := &canceledJIT{fakeAPI: h.api}
		h.s.cfg.API = api
		ctx, cancel := context.WithCancel(t.Context())
		go h.s.Scale(ctx, stats(1))
		synctest.Wait()
		cancel()
		synctest.Sleep(time.Minute)
		if st := h.s.Stats(); api.requests.Load() != 1 || st.Started != 0 || st.Failed != 0 {
			t.Fatalf("canceled JIT was retried or counted as a failure: %+v, requests=%d", st, api.requests.Load())
		}
	})
}

func TestCanceledMessageIsNotAcknowledged(t *testing.T) {
	h := newHarness(t, 0, 1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	msg := stats(1)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1}}}
	if err := h.s.Scale(ctx, msg); !errors.Is(err, context.Canceled) {
		t.Fatalf("Scale returned %v, want context.Canceled to preserve the message", err)
	}
	if len(h.jobs.acquired) != 0 || h.api.nextID != 0 {
		t.Fatal("canceled message started work")
	}
}
