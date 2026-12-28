// Package health serves liveness, readiness, and Prometheus text metrics.
package health

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"sync/atomic"
	"time"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

// Server exposes /healthz, /readyz, and /metrics.
type Server struct {
	ready atomic.Bool
	stats atomic.Pointer[func() scaler.Stats]
	srv   *http.Server
}

// New returns a Server. Metrics show only readiness until SetStats is called.
func New(addr string) *Server {
	s := &Server{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !s.ready.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintln(w, "ready")
	})
	mux.HandleFunc("GET /metrics", s.metrics)
	s.srv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	return s
}

// SetReady marks the controller as connected to GitHub.
func (s *Server) SetReady(v bool) { s.ready.Store(v) }

// SetStats installs the metrics source.
func (s *Server) SetStats(f func() scaler.Stats) { s.stats.Store(&f) }

// Serve listens until ctx is cancelled.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.srv.Addr)
	if err != nil {
		return fmt.Errorf("health listen: %w", err)
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.srv.Shutdown(shutdownCtx)
	}()
	if err := s.srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	ready := 0
	if s.ready.Load() {
		ready = 1
	}
	fmt.Fprintf(w, "# HELP gvx_runner_ready Whether the controller holds a message session.\n# TYPE gvx_runner_ready gauge\ngvx_runner_ready %d\n", ready)
	f := s.stats.Load()
	if f == nil {
		return
	}
	st := (*f)()
	fmt.Fprintf(w, "# HELP gvx_runner_desired Runners the scale set wants online.\n# TYPE gvx_runner_desired gauge\ngvx_runner_desired %d\n", st.Desired)
	fmt.Fprintf(w, "# HELP gvx_runner_sandboxes Runner sandboxes by phase.\n# TYPE gvx_runner_sandboxes gauge\n")
	fmt.Fprintf(w, "gvx_runner_sandboxes{phase=\"idle\"} %d\ngvx_runner_sandboxes{phase=\"busy\"} %d\ngvx_runner_sandboxes{phase=\"draining\"} %d\n", st.Idle, st.Busy, st.Draining)
	fmt.Fprintf(w, "# HELP gvx_runner_started_total Runner sandboxes started.\n# TYPE gvx_runner_started_total counter\ngvx_runner_started_total %d\n", st.Started)
	fmt.Fprintf(w, "# HELP gvx_runner_start_failures_total Runner sandboxes that failed to start.\n# TYPE gvx_runner_start_failures_total counter\ngvx_runner_start_failures_total %d\n", st.Failed)
	fmt.Fprintf(w, "# HELP gvx_runner_jobs_started_total Jobs started on this scale set.\n# TYPE gvx_runner_jobs_started_total counter\ngvx_runner_jobs_started_total %d\n", st.JobsStarted)
	fmt.Fprintf(w, "# HELP gvx_runner_jobs_completed_total Jobs completed on this scale set by result.\n# TYPE gvx_runner_jobs_completed_total counter\n")
	results := make([]string, 0, len(st.JobsCompleted))
	for k := range st.JobsCompleted {
		results = append(results, k)
	}
	sort.Strings(results)
	for _, k := range results {
		fmt.Fprintf(w, "gvx_runner_jobs_completed_total{result=%q} %d\n", k, st.JobsCompleted[k])
	}
	fmt.Fprint(w, "# HELP gvx_runner_job_queue_wait_seconds Seconds from queue entry to runner assignment.\n# TYPE gvx_runner_job_queue_wait_seconds summary\n")
	fmt.Fprintf(w, "gvx_runner_job_queue_wait_seconds_sum %g\ngvx_runner_job_queue_wait_seconds_count %d\n", st.JobQueueWaitSecondsSum, st.JobQueueWaitCount)
}
