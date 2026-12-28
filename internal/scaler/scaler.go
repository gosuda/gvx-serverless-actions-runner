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

// Sandbox tracks a runner until its resources are gone. Stop requests cleanup
// and may be called concurrently. Only closing Done releases the slot.
type Sandbox interface {
	Done() <-chan struct{}
	Err() error
	Stop()
}

// StartFunc launches a sandbox with the given JIT configuration. Return nil
// only if no sandbox was created. A partial or uncertain creation must return
// a handle alongside the error so the scaler can stop it and await Done.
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
	phaseStarting phase = iota
	phaseIdle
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
	cfg    Config
	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.Mutex
	runners       map[string]*runner
	desired       int
	demandVersion uint64
	reconciling   chan struct{}
	pending       bool
	retryCancel   context.CancelFunc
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
	ctx, cancel := context.WithCancel(ctx)
	return &Scaler{
		cancel:        cancel,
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
	// Returning nil acknowledges the message even if cancellation prevented
	// us from acquiring any of its jobs.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}

	// Exits and retry timers can run while AcquireJobs is waiting. Apply
	// decreases immediately, but only grow after a successful acquisition.
	var target int
	var pendingVersion uint64
	if msg.Statistics != nil {
		target = min(s.cfg.MaxRunners, s.cfg.MinRunners+msg.Statistics.TotalAssignedJobs)
		s.mu.Lock()
		s.demandVersion++
		if len(msg.JobAvailableMessages) == 0 || target <= s.desired {
			s.desired = target
		} else {
			pendingVersion = s.demandVersion
		}
		s.mu.Unlock()
	}

	// A failure makes the listener redeliver the message. Acquiring twice is a no-op.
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
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if pendingVersion != 0 {
		s.mu.Lock()
		// A newer statistics message supersedes an in-flight increase.
		if pendingVersion == s.demandVersion {
			s.desired = target
		}
		s.mu.Unlock()
	}
	for _, j := range msg.JobStartedMessages {
		s.jobStarted(j)
	}
	for _, j := range msg.JobCompletedMessages {
		s.jobCompleted(j)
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
	if s.retryCancel != nil {
		s.retryCancel()
		s.retryCancel = nil
	}
	r, ok := s.runners[j.RunnerName]
	if !ok {
		s.cfg.Logger.Info("Job started on an untracked runner", slog.String("runner", j.RunnerName))
		return
	}
	if r.phase == phaseIdle || r.phase == phaseStarting {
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
	if r.sandbox != nil && s.ctx.Err() == nil {
		s.drain(r)
	}
}

func (s *Scaler) drain(r *runner) {
	sb := r.sandbox
	s.wg.Go(func() {
		select {
		case <-s.ctx.Done():
		case <-sb.Done():
		case <-time.After(s.cfg.DrainTimeout):
			s.cfg.Logger.Warn("Runner did not exit after its job, stopping it", slog.String("runner", r.name))
			sb.Stop()
		}
	})
}

// Only one caller launches or removes runners. Other events update the
// desired state without waiting for I/O and request another pass.
func (s *Scaler) reconcile(ctx context.Context) {
	s.mu.Lock()
	if ctx.Err() != nil || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	if s.reconciling != nil {
		s.pending = true
		s.mu.Unlock()
		return
	}
	s.reconciling = make(chan struct{})
	for {
		s.pending = false
		s.mu.Unlock()
		s.adjust(ctx)
		s.mu.Lock()
		if !s.pending || s.ctx.Err() != nil {
			close(s.reconciling)
			s.reconciling = nil
			s.mu.Unlock()
			return
		}
		ctx = s.ctx
	}
}

// Starting, idle and busy runners satisfy demand. Draining runners still
// occupy slots, so enforce MaxRunners against len(s.runners).
func (s *Scaler) activeLocked() int {
	active := 0
	for _, r := range s.runners {
		if r.phase != phaseDraining {
			active++
		}
	}
	return active
}

func (s *Scaler) adjust(ctx context.Context) {
	for {
		s.mu.Lock()
		if s.ctx.Err() != nil || ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		active := s.activeLocked()
		if active >= s.desired {
			surplus := active - s.desired
			s.mu.Unlock()
			if surplus > 0 {
				s.removeIdle(ctx)
			}
			return
		}
		if len(s.runners) >= s.cfg.MaxRunners || s.cfg.Now().Before(s.backoffUntil) {
			s.mu.Unlock()
			return
		}
		r := &runner{name: s.runnerName(), phase: phaseStarting}
		for s.runners[r.name] != nil {
			r.name = s.runnerName()
		}
		s.runners[r.name] = r
		s.mu.Unlock()

		if !s.startRunner(ctx, r) {
			return
		}
	}
}

func (s *Scaler) removeIdle(ctx context.Context) {
	s.mu.Lock()
	now := s.cfg.Now()
	var idle []*runner
	for _, r := range s.runners {
		if r.phase == phaseIdle && now.Sub(r.created) >= s.cfg.IdleGrace {
			idle = append(idle, r)
		}
	}
	s.mu.Unlock()
	for _, r := range idle {
		s.mu.Lock()
		needed := s.activeLocked() > s.desired && s.runners[r.name] == r && r.phase == phaseIdle
		s.mu.Unlock()
		if !needed || ctx.Err() != nil || s.ctx.Err() != nil {
			return
		}
		// GitHub refuses to remove a runner that holds a job, which protects
		// a runner whose JobStarted message has not arrived yet.
		if err := s.cfg.API.RemoveRunner(ctx, r.id); err != nil {
			s.cfg.Logger.Info("Keeping idle runner that GitHub refused to remove", slog.String("runner", r.name), slog.Any("error", err))
			continue
		}
		s.mu.Lock()
		r.phase = phaseDraining
		s.mu.Unlock()
		s.cfg.Logger.Info("Scaling down idle runner", slog.String("runner", r.name))
		s.wg.Go(r.sandbox.Stop)
	}
}

// The JIT request may outlive the demand that reserved this slot. Check
// again before launching. A nil handle and nil error mean we no longer need it.
func (s *Scaler) launch(ctx context.Context, r *runner) (Sandbox, error) {
	req, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	jit, err := s.cfg.API.GenerateJitRunnerConfig(req, &scaleset.RunnerScaleSetJitRunnerSetting{Name: r.name}, s.cfg.ScaleSetID)
	stop()
	cancel()
	if err != nil {
		if ctx.Err() != nil || s.ctx.Err() != nil {
			return nil, nil
		}
		return nil, fmt.Errorf("generate JIT config: %w", err)
	}
	s.mu.Lock()
	if jit.Runner != nil {
		r.id = int64(jit.Runner.ID)
	}
	needed := r.phase == phaseStarting && s.activeLocked() <= s.desired && !s.cfg.Now().Before(s.backoffUntil)
	s.mu.Unlock()
	if !needed || ctx.Err() != nil || s.ctx.Err() != nil {
		return nil, nil
	}
	sb, err := s.cfg.Start(s.ctx, r.name, jit.EncodedJITConfig)
	if sb == nil && err == nil {
		return nil, fmt.Errorf("missing sandbox handle")
	}
	return sb, err
}

func (s *Scaler) startRunner(ctx context.Context, r *runner) bool {
	sb, err := s.launch(ctx, r)
	s.mu.Lock()
	if sb == nil {
		delete(s.runners, r.name)
	} else {
		r.sandbox = sb
		r.created = s.cfg.Now()
		switch {
		case err != nil:
			r.phase = phaseDraining
			s.wg.Go(sb.Stop)
		case r.phase == phaseDraining:
			// The job finished while the backend was still returning the handle.
			s.drain(r)
		case r.phase == phaseStarting:
			r.phase = phaseIdle
		}
		s.wg.Go(func() { s.watch(r) })
	}
	if err != nil {
		s.failed++
		s.recordFailureLocked(sb == nil)
	} else if sb != nil {
		s.started++
	}
	s.mu.Unlock()

	if err != nil {
		s.cfg.Logger.Error("Start runner failed", slog.String("runner", r.name), slog.Any("error", err))
	} else if sb != nil {
		s.cfg.Logger.Info("Runner sandbox started", slog.String("runner", r.name), slog.Int64("runnerId", r.id))
		return true
	}
	if r.id != 0 {
		_ = s.cfg.API.RemoveRunner(context.WithoutCancel(ctx), r.id)
	}
	// A failed start with a handle still occupies its slot. Other slots
	// remain available while cleanup is pending.
	return sb != nil
}

// Without a handle there will be no exit to trigger another attempt. For
// failed sandboxes, allow two immediate replacements before backing off.
func (s *Scaler) recordFailureLocked(noHandle bool) {
	s.earlyExits++
	if s.ctx.Err() != nil || (!noHandle && s.earlyExits < 3) {
		return
	}
	if s.retryCancel != nil {
		s.retryCancel()
	}
	exponent := min(max(s.earlyExits-3, 0), 8)
	delay := min((5*time.Second)<<exponent, 5*time.Minute)
	s.backoffUntil = s.cfg.Now().Add(delay)
	ctx, cancel := context.WithCancel(s.ctx)
	s.retryCancel = cancel
	timer := time.NewTimer(delay)
	s.wg.Go(func() {
		defer cancel()
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			s.reconcile(s.ctx)
		}
	})
}

// watch forgets a runner when its sandbox exits and backs off when runners keep dying
// before they take a job.
func (s *Scaler) watch(r *runner) {
	<-r.sandbox.Done()
	s.mu.Lock()
	delete(s.runners, r.name)
	early := r.phase == phaseIdle
	if early {
		s.recordFailureLocked(false)
	}
	s.mu.Unlock()

	s.reconcile(s.ctx)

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
	s.cancel()
	running := s.reconciling
	s.mu.Unlock()
	// A start already in flight may still hand us a sandbox after cancellation.
	if running != nil {
		<-running
	}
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
