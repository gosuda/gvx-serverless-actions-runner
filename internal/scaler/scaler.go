// Package scaler turns runner scale set messages into ephemeral gvx runner sandboxes.
//
// The scaler follows statistics.TotalAssignedJobs: it starts one just-in-time runner per
// assigned job (plus MinRunners), and every runner leaves after one job. With MinRunners
// at zero, no sandbox exists while no job waits.
package scaler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// Sandbox is one running runner sandbox.
type Sandbox interface {
	Done() <-chan struct{}
	Err() error
	Stop()
}

// StartFunc launches a sandbox that runs the runner with the given JIT configuration.
type StartFunc func(ctx context.Context, name, jitConfig string) (Sandbox, error)

// RunnerAPI is the subset of *scaleset.Client the scaler needs.
type RunnerAPI interface {
	GenerateJitRunnerConfig(ctx context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// JobAcquirer is the subset of the message session client the scaler needs.
type JobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

// Config configures a Scaler.
type Config struct {
	ScaleSetID   int
	ScaleSetName string
	MinRunners   int
	MaxRunners   int
	// IdleGrace is the minimum age of an idle runner before scale-down may remove it.
	IdleGrace time.Duration
	// DrainTimeout bounds how long a runner may linger after its job completed.
	DrainTimeout time.Duration
	API          RunnerAPI
	Jobs         JobAcquirer
	Start        StartFunc
	Logger       *slog.Logger
	Now          func() time.Time
}

type phase int

const (
	phaseIdle phase = iota
	phaseBusy
	phaseDraining
)

type runner struct {
	name    string
	id      int64
	sandbox Sandbox
	created time.Time
	phase   phase
}

// Stats is a point-in-time view of the scaler for metrics.
type Stats struct {
	Desired, Idle, Busy, Draining int
	Started, Failed, JobsStarted  uint64
	JobsCompleted                 map[string]uint64
	JobQueueWaitCount             uint64
	JobQueueWaitSecondsSum        float64
}

// Scaler implements listener.Scaler.
type Scaler struct {
	cfg Config
	ctx context.Context

	mu            sync.Mutex
	runners       map[string]*runner
	desired       int
	earlyExits    int
	backoffUntil  time.Time
	started       uint64
	failed        uint64
	jobStatistics jobMetrics
	wg            sync.WaitGroup
}

var _ listener.Scaler = (*Scaler)(nil)

// New returns a Scaler. ctx bounds the lifetime of every sandbox it starts.
func New(ctx context.Context, cfg Config) *Scaler {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	return &Scaler{
		cfg:           cfg,
		ctx:           ctx,
		runners:       make(map[string]*runner),
		jobStatistics: newJobMetrics(),
	}
}

// Scale reacts to one message. A nil message (long poll timeout) only reconciles,
// which replaces runners that exited and removes surplus idle runners.
func (s *Scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if msg == nil {
		s.reconcile(ctx)
		return nil
	}

	// Acquire first so GitHub assigns the jobs to this scale set quickly. A failure makes
	// the listener redeliver the message; acquiring twice is a no-op.
	if len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, j := range msg.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}
		acquired, err := s.cfg.Jobs.AcquireJobs(ctx, ids)
		if err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
		s.cfg.Logger.Info("Acquired jobs", slog.Int("requested", len(ids)), slog.Int("acquired", len(acquired)))
	}
	for _, j := range msg.JobStartedMessages {
		s.jobStarted(j)
	}
	for _, j := range msg.JobCompletedMessages {
		s.jobCompleted(j)
	}
	if msg.Statistics != nil {
		s.mu.Lock()
		s.desired = min(s.cfg.MaxRunners, s.cfg.MinRunners+msg.Statistics.TotalAssignedJobs)
		s.mu.Unlock()
	}
	s.reconcile(ctx)
	return nil
}

func (s *Scaler) jobStarted(j *scaleset.JobStarted) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobStatistics.recordStart(j, s.cfg.Now())
	s.earlyExits = 0
	s.backoffUntil = time.Time{}
	r, ok := s.runners[j.RunnerName]
	if !ok {
		s.cfg.Logger.Info("Job started on an untracked runner", slog.String("runner", j.RunnerName))
		return
	}
	if r.phase == phaseIdle {
		r.phase = phaseBusy
	}
	s.cfg.Logger.Info("Job started",
		slog.String("runner", r.name),
		slog.String("repository", j.OwnerName+"/"+j.RepositoryName),
		slog.String("job", j.JobDisplayName),
		slog.Int64("workflowRunId", j.WorkflowRunID))
}

func (s *Scaler) jobCompleted(j *scaleset.JobCompleted) {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := j.Result
	if result == "" {
		result = "unknown"
	}
	s.jobStatistics.recordCompletion(j.RunnerRequestID, result, s.cfg.Now())
	r, ok := s.runners[j.RunnerName]
	if !ok {
		return
	}
	s.cfg.Logger.Info("Job completed", slog.String("runner", r.name), slog.String("result", result), slog.String("job", j.JobDisplayName))
	if r.phase == phaseDraining {
		return
	}
	// The ephemeral runner exits by itself after reporting; stop it if it lingers.
	r.phase = phaseDraining
	sb := r.sandbox
	s.wg.Go(func() {
		select {
		case <-sb.Done():
		case <-time.After(s.cfg.DrainTimeout):
			s.cfg.Logger.Warn("Runner did not exit after its job, stopping it", slog.String("runner", r.name))
			sb.Stop()
		}
	})
}

// reconcile moves the number of idle and busy runners toward the desired count.
func (s *Scaler) reconcile(ctx context.Context) {
	s.mu.Lock()
	active := 0
	var idle []*runner
	for _, r := range s.runners {
		switch r.phase {
		case phaseIdle:
			active++
			idle = append(idle, r)
		case phaseBusy:
			active++
		}
	}
	desired := s.desired
	now := s.cfg.Now()
	backoffUntil := s.backoffUntil
	s.mu.Unlock()

	switch {
	case desired > active:
		if now.Before(backoffUntil) {
			s.cfg.Logger.Warn("Runner start is in backoff after early exits", slog.Time("until", backoffUntil))
			return
		}
		s.cfg.Logger.Info("Scaling up", slog.Int("active", active), slog.Int("desired", desired))
		for range desired - active {
			if err := s.startRunner(ctx); err != nil {
				s.cfg.Logger.Error("Start runner failed", slog.Any("error", err))
				s.mu.Lock()
				s.failed++
				s.mu.Unlock()
				return
			}
		}
	case desired < active:
		surplus := active - desired
		for _, r := range idle {
			if surplus == 0 {
				break
			}
			if now.Sub(r.created) < s.cfg.IdleGrace {
				continue
			}
			// Deregister first: GitHub refuses to remove a runner that holds a job,
			// which protects a runner whose JobStarted message has not arrived yet.
			if err := s.cfg.API.RemoveRunner(ctx, r.id); err != nil {
				s.cfg.Logger.Info("Keeping idle runner that GitHub refused to remove", slog.String("runner", r.name), slog.Any("error", err))
				continue
			}
			s.mu.Lock()
			r.phase = phaseDraining
			s.mu.Unlock()
			s.cfg.Logger.Info("Scaling down idle runner", slog.String("runner", r.name))
			sb := r.sandbox
			s.wg.Go(sb.Stop)
			surplus--
		}
	}
}

func (s *Scaler) startRunner(ctx context.Context) error {
	name := s.runnerName()
	jit, err := s.cfg.API.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name}, s.cfg.ScaleSetID)
	if err != nil {
		return fmt.Errorf("generate JIT config for %s: %w", name, err)
	}
	var id int64
	if jit.Runner != nil {
		id = int64(jit.Runner.ID)
	}
	sb, err := s.cfg.Start(s.ctx, name, jit.EncodedJITConfig)
	if err != nil {
		if id != 0 {
			_ = s.cfg.API.RemoveRunner(context.WithoutCancel(ctx), id)
		}
		return fmt.Errorf("start sandbox %s: %w", name, err)
	}
	r := &runner{name: name, id: id, sandbox: sb, created: s.cfg.Now()}
	s.mu.Lock()
	s.runners[name] = r
	s.started++
	s.mu.Unlock()
	s.cfg.Logger.Info("Runner sandbox started", slog.String("runner", name), slog.Int64("runnerId", id))
	s.wg.Go(func() { s.watch(r) })
	return nil
}

// watch forgets a runner when its sandbox exits and backs off when runners keep dying
// before they take a job.
func (s *Scaler) watch(r *runner) {
	<-r.sandbox.Done()
	s.mu.Lock()
	delete(s.runners, r.name)
	early := r.phase == phaseIdle
	if early {
		s.earlyExits++
		if s.earlyExits >= 3 {
			d := min(time.Duration(1<<min(s.earlyExits-3, 8))*5*time.Second, 5*time.Minute)
			s.backoffUntil = s.cfg.Now().Add(d)
		}
	}
	s.mu.Unlock()

	attrs := []any{slog.String("runner", r.name), slog.Any("exit", r.sandbox.Err())}
	if !early {
		s.cfg.Logger.Info("Runner sandbox exited", attrs...)
		return
	}
	s.cfg.Logger.Warn("Runner sandbox exited before it ran a job", attrs...)
	if r.id != 0 {
		_ = s.cfg.API.RemoveRunner(context.WithoutCancel(s.ctx), r.id)
	}
}

// Shutdown stops every sandbox and waits for the watchers to finish.
func (s *Scaler) Shutdown(ctx context.Context) {
	s.mu.Lock()
	all := make([]*runner, 0, len(s.runners))
	for _, r := range s.runners {
		all = append(all, r)
	}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, r := range all {
		wg.Go(func() {
			s.cfg.Logger.Info("Stopping runner sandbox", slog.String("runner", r.name))
			r.sandbox.Stop()
			if r.id != 0 {
				_ = s.cfg.API.RemoveRunner(ctx, r.id)
			}
		})
	}
	wg.Wait()
	s.wg.Wait()
}

// Stats returns a snapshot for metrics.
func (s *Scaler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Desired: s.desired, Started: s.started, Failed: s.failed}
	s.jobStatistics.snapshot(&st)
	for _, r := range s.runners {
		switch r.phase {
		case phaseIdle:
			st.Idle++
		case phaseBusy:
			st.Busy++
		case phaseDraining:
			st.Draining++
		}
	}
	return st
}

func (s *Scaler) runnerName() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	prefix := s.cfg.ScaleSetName
	if len(prefix) > 54 {
		prefix = prefix[:54]
	}
	return prefix + "-" + hex.EncodeToString(b[:])
}
