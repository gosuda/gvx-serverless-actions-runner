package scaler

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

// An empty acquisition result can arrive after an exit or retry deadline.
type heldAcquisition chan error

func (a heldAcquisition) AcquireJobs(context.Context, []int64) ([]int64, error) {
	return nil, <-a
}

func pendingMessage(assigned int) *scaleset.RunnerScaleSetMessage {
	msg := stats(assigned)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7}}}
	return msg
}

func TestExitDuringAcquisitionUsesLowerDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		jobs := make(heldAcquisition)
		h.s.cfg.Jobs = jobs
		h.scale(t, stats(1))
		name, sb := h.live(t)
		msg := pendingMessage(0)
		msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name}}
		result := make(chan error, 1)
		go func() { result <- h.s.Scale(t.Context(), msg) }()
		synctest.Wait()
		sb.exit()
		synctest.Wait()
		jobs <- nil
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if st := h.s.Stats(); st.Desired != 0 || st.Idle != 0 || st.Started != 1 || h.api.nextID != 1 {
			t.Fatalf("exit raced acquisition: %+v, JIT requests=%d", st, h.api.nextID)
		}
	})
}

func TestRetryDuringAcquisitionUsesLowerDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		jobs := make(heldAcquisition)
		h.s.cfg.Jobs = jobs
		h.s.cfg.Now = time.Now
		h.api.jitFailed = true
		h.scale(t, stats(1))
		h.api.mu.Lock()
		h.api.jitFailed = false
		h.api.mu.Unlock()
		result := make(chan error, 1)
		go func() { result <- h.s.Scale(t.Context(), pendingMessage(0)) }()
		synctest.Wait()
		synctest.Sleep(6 * time.Second)
		jobs <- nil
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if st := h.s.Stats(); st.Desired != 0 || st.Idle != 0 || st.Started != 0 || st.Failed != 1 || h.api.nextID != 0 {
			t.Fatalf("retry raced acquisition: %+v, JIT requests=%d", st, h.api.nextID)
		}
	})
}

func TestIncreasedDemandWaitsForSuccessfulAcquisition(t *testing.T) {
	for _, outcome := range []string{"failed", "canceled", "superseded"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 2)
				jobs := make(heldAcquisition, 1)
				h.s.cfg.Jobs = jobs
				msg := pendingMessage(2)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() { result <- h.s.Scale(ctx, msg) }()
				synctest.Wait()
				h.scale(t, nil)
				if h.api.nextID != 0 {
					t.Error("started before acquiring jobs")
				}
				var failure, wantErr error
				switch outcome {
				case "failed":
					failure = errors.New("acquisition failed")
					wantErr = failure
				case "canceled":
					cancel()
					wantErr = context.Canceled
				case "superseded":
					h.scale(t, stats(0))
				}
				jobs <- failure
				if err := <-result; !errors.Is(err, wantErr) {
					t.Errorf("Scale returned %v, want %v", err, wantErr)
				}
				h.scale(t, nil)
				if st := h.s.Stats(); st.Desired != 0 || st.Started != 0 {
					t.Errorf("published obsolete demand: %+v", st)
				}
				for range 2 {
					jobs <- nil
					h.scale(t, msg)
				}
				if st := h.s.Stats(); st.Desired != 2 || st.Idle != 2 || h.api.nextID != 2 {
					t.Errorf("after redelivery: %+v, JIT requests=%d", st, h.api.nextID)
				}
			})
		})
	}
}
