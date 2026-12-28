package scaler

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

type fakeSandbox struct {
	done    chan struct{}
	once    sync.Once
	stopped atomic.Bool
}

func newFakeSandbox() *fakeSandbox { return &fakeSandbox{done: make(chan struct{})} }

func (f *fakeSandbox) Done() <-chan struct{} { return f.done }
func (f *fakeSandbox) Err() error            { return nil }
func (f *fakeSandbox) Stop()                 { f.stopped.Store(true); f.exit() }
func (f *fakeSandbox) exit()                 { f.once.Do(func() { close(f.done) }) }

type fakeAPI struct {
	mu        sync.Mutex
	nextID    int
	removed   []int64
	refuse    map[int64]bool
	jitFailed bool
}

func (a *fakeAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.jitFailed {
		return nil, errors.New("boom")
	}
	a.nextID++
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: a.nextID, Name: s.Name}, EncodedJITConfig: "jit"}, nil
}

func (a *fakeAPI) RemoveRunner(_ context.Context, id int64) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.refuse[id] {
		return errors.New("runner is busy")
	}
	a.removed = append(a.removed, id)
	return nil
}

type fakeJobs struct{ acquired []int64 }

func (j *fakeJobs) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	j.acquired = append(j.acquired, ids...)
	return ids, nil
}

type harness struct {
	s       *Scaler
	api     *fakeAPI
	jobs    *fakeJobs
	mu      sync.Mutex
	started map[string]*fakeSandbox
	now     time.Time
}

func newHarness(t *testing.T, minR, maxR int) *harness {
	t.Helper()
	h := &harness{api: &fakeAPI{refuse: map[int64]bool{}}, jobs: &fakeJobs{}, started: map[string]*fakeSandbox{}, now: time.Unix(1000, 0)}
	h.s = New(context.Background(), Config{
		ScaleSetID: 1, ScaleSetName: "gvx", MinRunners: minR, MaxRunners: maxR, IdleGrace: time.Minute,
		API: h.api, Jobs: h.jobs,
		Start: func(_ context.Context, name, jit string) (Sandbox, error) {
			if jit != "jit" {
				t.Errorf("jit = %q", jit)
			}
			sb := newFakeSandbox()
			h.mu.Lock()
			// Count the new start and every prior sandbox still waiting for Done.
			occupied := 1
			for _, previous := range h.started {
				select {
				case <-previous.Done():
				default:
					occupied++
				}
			}
			if occupied > maxR {
				t.Errorf("starting sandbox with %d occupied slots, limit %d", occupied, maxR)
			}
			h.started[name] = sb
			h.mu.Unlock()
			return sb, nil
		},
		Now: func() time.Time { return h.now },
	})
	t.Cleanup(func() { h.s.Shutdown(context.Background()) })
	return h
}

func stats(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *harness) active() int { st := h.s.Stats(); return st.Idle + st.Busy }

func TestScaleToZeroStartsNothingWithoutJobs(t *testing.T) {
	h := newHarness(t, 0, 4)
	if err := h.s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	if err := h.s.Scale(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if n := len(h.started); n != 0 {
		t.Fatalf("started %d sandboxes with no jobs, want 0", n)
	}
}

func TestOneSandboxPerJobAndBackToZero(t *testing.T) {
	h := newHarness(t, 0, 4)
	msg := stats(2)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7}}, {JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 8}}}
	if err := h.s.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(h.jobs.acquired) != 2 {
		t.Errorf("acquired %v, want 2 jobs", h.jobs.acquired)
	}
	if got := h.active(); got != 2 {
		t.Fatalf("active = %d, want 2", got)
	}

	// Both jobs run and complete; the ephemeral runners exit by themselves.
	var names []string
	for n := range h.started {
		names = append(names, n)
	}
	done := stats(0)
	for _, n := range names {
		done.JobStartedMessages = append(done.JobStartedMessages, &scaleset.JobStarted{RunnerName: n})
		done.JobCompletedMessages = append(done.JobCompletedMessages, &scaleset.JobCompleted{RunnerName: n, Result: "succeeded"})
	}
	if err := h.s.Scale(context.Background(), done); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		h.started[n].exit()
	}
	waitFor(t, func() bool { st := h.s.Stats(); return st.Idle+st.Busy+st.Draining == 0 })
	if len(h.started) != 2 {
		t.Errorf("started %d sandboxes, want no replacements at zero demand", len(h.started))
	}
	if got := h.s.Stats().JobsCompleted["succeeded"]; got != 2 {
		t.Errorf("succeeded = %d, want 2", got)
	}
}

func TestMaxRunnersCapsConcurrency(t *testing.T) {
	h := newHarness(t, 0, 3)
	if err := h.s.Scale(context.Background(), stats(10)); err != nil {
		t.Fatal(err)
	}
	if got := h.active(); got != 3 {
		t.Fatalf("active = %d, want max-runners 3", got)
	}
}

func TestMinRunnersKeepsWarmPool(t *testing.T) {
	h := newHarness(t, 1, 3)
	if err := h.s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	if got := h.active(); got != 1 {
		t.Fatalf("active = %d, want 1 warm runner", got)
	}
}

func TestSurplusIdleRunnerIsRemovedAfterGrace(t *testing.T) {
	h := newHarness(t, 0, 4)
	if err := h.s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	// The job was cancelled before a runner took it.
	if err := h.s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	if got := h.active(); got != 1 {
		t.Fatalf("active = %d before grace, want 1", got)
	}
	h.now = h.now.Add(2 * time.Minute)
	if err := h.s.Scale(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.s.Stats().Idle+h.s.Stats().Draining == 0 })
	if len(h.api.removed) != 1 {
		t.Errorf("removed %v, want the idle runner deregistered", h.api.removed)
	}
}

func TestIdleRunnerHoldingAJobIsKept(t *testing.T) {
	h := newHarness(t, 0, 4)
	if err := h.s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	h.api.refuse[1] = true // GitHub says the runner already holds a job.
	h.now = h.now.Add(2 * time.Minute)
	if err := h.s.Scale(context.Background(), stats(0)); err != nil {
		t.Fatal(err)
	}
	for _, sb := range h.started {
		if sb.stopped.Load() {
			t.Fatal("stopped a runner that GitHub refused to remove")
		}
	}
}

func TestExitedRunnerIsReplacedWhileDemandRemains(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 4)
		h.scale(t, stats(1))
		_, sb := h.live(t)
		sb.exit()
		synctest.Wait()
		if st := h.s.Stats(); st.Started != 2 || st.Idle != 1 {
			t.Fatalf("expected one replacement without another poll, got %+v", st)
		}
	})
}

func TestEarlyExitsBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		h.s.cfg.Now = time.Now
		h.scale(t, stats(1))
		for range 3 {
			_, sb := h.live(t)
			sb.exit()
			synctest.Wait()
		}
		synctest.Sleep(5*time.Second - time.Nanosecond)
		h.scale(t, nil)
		if st := h.s.Stats(); st.Started != 3 || st.Idle != 0 {
			t.Fatalf("during backoff: %+v", st)
		}
		synctest.Sleep(time.Nanosecond)
		if st := h.s.Stats(); st.Started != 4 || st.Idle != 1 {
			t.Fatalf("at backoff expiry: %+v", st)
		}
	})
}

func TestStartFailureDoesNotStopTheListener(t *testing.T) {
	h := newHarness(t, 0, 2)
	h.api.jitFailed = true
	if err := h.s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatalf("Scale returned %v, want nil so the listener keeps polling", err)
	}
	if h.s.Stats().Failed != 1 {
		t.Errorf("failed = %d, want 1", h.s.Stats().Failed)
	}
}
