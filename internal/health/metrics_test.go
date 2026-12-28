package health

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

func TestJobMetricsHTTP(t *testing.T) {
	sc := scaler.New(t.Context(), scaler.Config{})
	s := New("")
	s.SetStats(sc.Stats)
	s.SetReady(true)

	queued := time.Unix(100, 0)
	for _, id := range []int64{12345, 12345, 12346} {
		job := scaleset.JobMessageBase{
			RunnerRequestID: id, JobID: "private-job", RepositoryName: "private-repo",
			QueueTime: queued, ScaleSetAssignTime: queued.Add(time.Second), RunnerAssignTime: queued.Add(1250 * time.Millisecond),
		}
		msg := &scaleset.RunnerScaleSetMessage{
			JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: job}},
			JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: job, Result: "succeeded"}},
		}
		if err := sc.Scale(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}

	rec := httptest.NewRecorder()
	s.srv.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", rec.Code)
	}
	body := rec.Body.String()
	lines := strings.Split(body, "\n")
	for _, want := range []string{
		"gvx_runner_ready 1",
		"gvx_runner_desired 0",
		"gvx_runner_sandboxes{phase=\"idle\"} 0",
		"gvx_runner_sandboxes{phase=\"busy\"} 0",
		"gvx_runner_sandboxes{phase=\"draining\"} 0",
		"gvx_runner_started_total 0",
		"gvx_runner_start_failures_total 0",
		"gvx_runner_jobs_started_total 2",
		"gvx_runner_jobs_completed_total{result=\"succeeded\"} 2",
		"# TYPE gvx_runner_job_queue_wait_seconds summary",
		"gvx_runner_job_queue_wait_seconds_count 2",
		"gvx_runner_job_queue_wait_seconds_sum 2.5",
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, private := range []string{"private-job", "private-repo", "12345", "12346"} {
		if strings.Contains(body, private) {
			t.Errorf("unexpected job metadata %q in metrics", private)
		}
	}
}
