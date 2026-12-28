package scaler

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

type partialAcquirer struct{ requested []int64 }

func (a *partialAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	a.requested = append(a.requested, ids...)
	return []int64{7}, nil
}

func TestAcquireJobsLogsPartialResponse(t *testing.T) {
	var logs bytes.Buffer
	jobs := &partialAcquirer{}
	s := New(t.Context(), Config{Jobs: jobs, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	msg := &scaleset.RunnerScaleSetMessage{JobAvailableMessages: []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 8}},
	}}
	if err := s.Scale(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(jobs.requested, []int64{7, 8}) {
		t.Fatalf("requested %v, want [7 8]", jobs.requested)
	}
	fields := strings.Fields(logs.String())
	if !slices.Contains(fields, "requested=2") || !slices.Contains(fields, "acquired=1") {
		t.Errorf("want requested=2 and acquired=1 in log, got %s", logs.String())
	}
}

func TestJobMetricsAcrossReconnect(t *testing.T) {
	s := New(t.Context(), Config{})
	scale := func(msg *scaleset.RunnerScaleSetMessage) {
		t.Helper()
		if err := s.Scale(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	job := scaleset.JobMessageBase{RunnerRequestID: 42}
	msg := &scaleset.RunnerScaleSetMessage{
		MessageID:            1,
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: job}},
		JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: job, Result: "succeeded"}},
	}
	scale(msg)
	// A new listener sends its initial statistics to the same scaler before polling.
	scale(&scaleset.RunnerScaleSetMessage{MessageID: listener.InitialMessageID, Statistics: &scaleset.RunnerScaleSetStatistic{}})
	msg.MessageID++
	scale(msg)
	if st := s.Stats(); st.JobsStarted != 1 || st.JobsCompleted["succeeded"] != 1 {
		t.Errorf("after redelivery: got %+v, want one start and one completion", st)
	}

	msg.JobStartedMessages[0].RunnerRequestID++
	msg.JobCompletedMessages[0].RunnerRequestID++
	scale(msg)
	if st := s.Stats(); st.JobsStarted != 2 || st.JobsCompleted["succeeded"] != 2 {
		t.Errorf("after a new request: got %+v, want two starts and two completions", st)
	}
}

func TestJobQueueWaitTimestamps(t *testing.T) {
	s := New(t.Context(), Config{})
	q := time.Unix(100, 0)
	msg := &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1, RunnerAssignTime: q}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 2, QueueTime: q, ScaleSetAssignTime: q.Add(time.Second)}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 3, QueueTime: q, RunnerAssignTime: q.Add(-time.Second)}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 4, QueueTime: q, RunnerAssignTime: q}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 5, QueueTime: q, RunnerAssignTime: q.Add(750 * time.Millisecond)}},
	}}
	if err := s.Scale(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.JobsStarted != 5 || st.JobQueueWaitCount != 2 || st.JobQueueWaitSecondsSum != 0.75 {
		t.Fatalf("got %+v, want five starts and two valid waits totaling 0.75 seconds", st)
	}
}

func TestJobMetricsExpirePerEvent(t *testing.T) {
	now := time.Unix(100, 0)
	s := New(t.Context(), Config{Now: func() time.Time { return now }})
	job := scaleset.JobMessageBase{RunnerRequestID: 42}
	start := &scaleset.JobStarted{JobMessageBase: job}
	done := &scaleset.JobCompleted{JobMessageBase: job}
	s.jobStarted(start)
	now = now.Add(jobEventTTL - time.Second)
	s.jobStarted(start)
	if got := s.Stats().JobsStarted; got != 1 {
		t.Fatalf("starts before expiry = %d, want 1", got)
	}
	s.jobCompleted(done)
	now = now.Add(time.Second)
	s.jobStarted(start)
	s.jobCompleted(done)
	if st := s.Stats(); st.JobsStarted != 2 || st.JobsCompleted["unknown"] != 1 {
		t.Errorf("got %+v, want only the start to have expired", st)
	}
}

func TestJobEventHistoryBound(t *testing.T) {
	m := newJobMetrics()
	now := time.Unix(100, 0)
	first := func(id int64) bool { return m.first(id, scaleset.MessageTypeJobStarted, now) }
	for i := 1; i <= maxJobEvents; i++ {
		if !first(int64(i)) {
			t.Fatalf("request %d counted as a duplicate", i)
		}
	}
	if first(maxJobEvents) || first(1) {
		t.Fatal("a replay evicted an event at capacity")
	}
	if !first(maxJobEvents+1) || first(2) || !first(1) {
		t.Fatal("a new event should evict only the oldest event")
	}
	if len(m.expires) != maxJobEvents || len(m.order) != maxJobEvents {
		t.Fatalf("history size = %d keys, %d ordered entries", len(m.expires), len(m.order))
	}
}

func TestRedeliveryStillUpdatesRunnerPhase(t *testing.T) {
	h := newHarness(t, 0, 1)
	job := scaleset.JobMessageBase{RunnerRequestID: 42}
	// The runner was untracked on first delivery.
	h.s.jobStarted(&scaleset.JobStarted{JobMessageBase: job})
	h.s.jobCompleted(&scaleset.JobCompleted{JobMessageBase: job})
	if err := h.s.Scale(t.Context(), stats(1)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.s.Stats().Idle == 1 })
	for name := range h.started {
		h.s.jobStarted(&scaleset.JobStarted{JobMessageBase: job, RunnerName: name})
		if st := h.s.Stats(); st.Busy != 1 || st.JobsStarted != 1 {
			t.Fatalf("start replay: got %+v, want one busy runner and one start", st)
		}
		h.s.jobCompleted(&scaleset.JobCompleted{JobMessageBase: job, RunnerName: name})
	}
	if st := h.s.Stats(); st.Draining != 1 || st.JobsCompleted["unknown"] != 1 {
		t.Errorf("completion replay: got %+v, want one draining runner and one completion", st)
	}
}
