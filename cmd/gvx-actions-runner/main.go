// Command gvx-actions-runner is a scale-to-zero GitHub Actions runner controller.
//
// It registers a runner scale set, long-polls GitHub for jobs, and starts one ephemeral
// runner per job inside a gvx sandbox. No sandbox runs while no job waits.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/config"
	"github.com/gosuda/gvx-serverless-actions-runner/internal/health"
	"github.com/gosuda/gvx-serverless-actions-runner/internal/sandbox"
	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

// Set by -ldflags at release time.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Printf("gvx-actions-runner %s (%s)\n", version, commit)
		return
	}
	cfg, err := config.Parse(os.Args[1:], os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gvx-actions-runner: %v\n", err)
		os.Exit(2)
	}
	if handled, err := runAsService(func(ctx context.Context) error { return run(ctx, cfg) }); handled {
		if err != nil {
			cfg.Logger().Error("Controller stopped", slog.Any("error", err))
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg); err != nil {
		cfg.Logger().Error("Controller stopped", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg *config.Config) error {
	logger := cfg.Logger()
	logger.Info("Starting", slog.String("version", version), slog.String("scaleSet", cfg.ScaleSetName), slog.String("url", cfg.RegistrationURL), slog.String("backend", cfg.Backend))

	hs := health.New(cfg.HealthAddr)
	if cfg.HealthAddr != "" {
		go func() {
			if err := hs.Serve(ctx); err != nil {
				logger.Error("Health server failed", slog.Any("error", err))
			}
		}()
	}

	backend, err := prepareBackend(ctx, cfg, logger)
	if err != nil {
		return err
	}

	if backend.close != nil {
		defer backend.close()
	}
	cleanup, finish := cleanupContext(ctx)
	defer finish()

	client, err := newScalesetClient(cfg)
	if err != nil {
		return fmt.Errorf("scaleset client: %w", err)
	}
	set, err := ensureScaleSet(ctx, client, cfg, logger)
	if err != nil {
		return err
	}
	client.SetSystemInfo(systemInfo(set.ID))
	if cfg.DeleteScaleSetOnExit {
		defer func() {
			logger.Info("Deleting scale set", slog.Int("scaleSetId", set.ID))
			if err := client.DeleteRunnerScaleSet(cleanup, set.ID); err != nil {
				logger.Error("Delete scale set failed", slog.Any("error", err))
			}
		}()
	}

	owner, err := os.Hostname()
	if err != nil || owner == "" {
		owner = cfg.ScaleSetName
	}

	jobs := &sessionHolder{}
	sc := scaler.New(ctx, scaler.Config{
		ScaleSetID:   set.ID,
		ScaleSetName: cfg.ScaleSetName,
		MinRunners:   cfg.MinRunners,
		MaxRunners:   cfg.MaxRunners,
		IdleGrace:    cfg.IdleGrace,
		API:          client,
		Jobs:         jobs,
		Start:        backend.start,
		Existing:     backend.existing,
		Logger:       logger.WithGroup("scaler"),
	})
	hs.SetStats(sc.Stats)
	defer shutdownOnCancel(ctx, cleanup, sc)()

	// Keep the scaler (and its running sandboxes) across session failures; only the
	// message session is recreated.
	backoff := time.Second
	for {
		err := listen(ctx, cleanup, client, set.ID, owner, cfg, sc, jobs, hs, logger)
		if ctx.Err() != nil {
			logger.Info("Shutting down")
			return nil
		}
		logger.Error("Listener stopped, reconnecting", slog.Any("error", err), slog.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func listen(ctx, cleanup context.Context, client *scaleset.Client, setID int, owner string, cfg *config.Config, sc *scaler.Scaler, jobs *sessionHolder, hs *health.Server, logger *slog.Logger) error {
	session, err := client.MessageSessionClient(ctx, setID, owner)
	if err != nil {
		return fmt.Errorf("create message session: %w", err)
	}
	defer func() {
		hs.SetReady(false)
		jobs.set(nil)
		closeCtx, cancel := context.WithTimeout(cleanup, 10*time.Second)
		defer cancel()
		if err := session.Close(closeCtx); err != nil {
			logger.Warn("Close message session failed", slog.Any("error", err))
		}
	}()
	jobs.set(session)

	l, err := listener.New(boundedSession{session, cleanup}, listener.Config{ScaleSetID: setID, MaxRunners: cfg.MaxRunners, Logger: logger.WithGroup("listener")})
	if err != nil {
		return fmt.Errorf("create listener: %w", err)
	}
	hs.SetReady(true)
	logger.Info("Listening for jobs", slog.Int("scaleSetId", setID), slog.Int("maxRunners", cfg.MaxRunners), slog.Int("minRunners", cfg.MinRunners))
	if err := l.Run(ctx, sc); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

type backend struct {
	start    scaler.StartFunc
	existing []scaler.Sandbox
	close    func()
}

// Inventory must succeed before the listener can request any JIT registrations.
func prepareBackend(ctx context.Context, cfg *config.Config, logger *slog.Logger) (backend, error) {
	opts := cfg.SandboxOptions()
	switch cfg.Backend {
	case config.BackendKubernetes:
		kc, err := sandbox.NewKubeLauncher(cfg.KubeOptions(), opts, logger.WithGroup("kube"))
		if err != nil {
			return backend{}, err
		}
		pods, err := kc.Recover(ctx)
		if err != nil {
			kc.Close()
			return backend{}, err
		}
		b := backend{close: kc.Close}
		for _, h := range pods {
			b.existing = append(b.existing, h)
		}
		logger.Info("Recovered runner Pod inventory", slog.Int("occupied", len(pods)), slog.Int("available", max(0, cfg.MaxRunners-len(pods))))
		b.start = func(ctx context.Context, name, jit string) (scaler.Sandbox, error) {
			h, err := kc.Start(ctx, name, jit)
			if h == nil {
				return nil, err
			}
			return h, err
		}
		return b, nil
	default:
		l := sandbox.NewLauncher(opts, logger.WithGroup("sandbox"))
		v, err := l.Version(ctx)
		if err != nil {
			return backend{}, err
		}
		logger.Info("Found rungvx", slog.String("version", v))
		if cfg.PrePull {
			t := time.Now()
			if err := l.Pull(ctx); err != nil {
				logger.Warn("Pre-pull failed; the first job pulls the image", slog.Any("error", err))
			} else {
				logger.Info("Runner image cached", slog.String("image", cfg.RunnerImage), slog.Duration("took", time.Since(t)))
			}
		}
		return backend{start: func(ctx context.Context, name, jit string) (scaler.Sandbox, error) {
			h, err := l.Start(ctx, name, jit)
			if h == nil {
				return nil, err
			}
			return h, err
		}}, nil
	}
}

func newScalesetClient(cfg *config.Config) (*scaleset.Client, error) {
	if cfg.UsesGitHubApp() {
		return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: cfg.RegistrationURL,
			GitHubAppAuth:   cfg.GitHubApp(),
			SystemInfo:      systemInfo(0),
		})
	}
	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     cfg.RegistrationURL,
		PersonalAccessToken: cfg.Token,
		SystemInfo:          systemInfo(0),
	})
}

// ensureScaleSet returns the named scale set, creating it or updating its labels as needed.
func ensureScaleSet(ctx context.Context, client *scaleset.Client, cfg *config.Config, logger *slog.Logger) (*scaleset.RunnerScaleSet, error) {
	groupID := 1
	if cfg.RunnerGroup != scaleset.DefaultRunnerGroup {
		g, err := client.GetRunnerGroupByName(ctx, cfg.RunnerGroup)
		if err != nil {
			return nil, fmt.Errorf("get runner group %q: %w", cfg.RunnerGroup, err)
		}
		groupID = g.ID
	}
	want := &scaleset.RunnerScaleSet{
		Name:          cfg.ScaleSetName,
		RunnerGroupID: groupID,
		Labels:        cfg.ScaleSetLabels(),
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	existing, err := client.GetRunnerScaleSet(ctx, groupID, cfg.ScaleSetName)
	if err != nil {
		return nil, fmt.Errorf("get scale set: %w", err)
	}
	if existing == nil {
		set, err := client.CreateRunnerScaleSet(ctx, want)
		if err != nil {
			return nil, fmt.Errorf("create scale set: %w", err)
		}
		logger.Info("Created scale set", slog.Int("id", set.ID), slog.String("name", set.Name))
		return set, nil
	}
	if !sameLabels(existing.Labels, want.Labels) {
		set, err := client.UpdateRunnerScaleSet(ctx, existing.ID, want)
		if err != nil {
			return nil, fmt.Errorf("update scale set labels: %w", err)
		}
		logger.Info("Updated scale set labels", slog.Int("id", set.ID))
		return set, nil
	}
	logger.Info("Using existing scale set", slog.Int("id", existing.ID), slog.String("name", existing.Name))
	return existing, nil
}

func sameLabels(a, b []scaleset.Label) bool {
	names := func(ls []scaleset.Label) []string {
		out := make([]string, 0, len(ls))
		for _, l := range ls {
			out = append(out, l.Name)
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(names(a), names(b))
}

func systemInfo(scaleSetID int) scaleset.SystemInfo {
	return scaleset.SystemInfo{
		System:     "gvx-serverless-actions-runner",
		Subsystem:  "controller",
		Version:    version,
		CommitSHA:  commit,
		ScaleSetID: scaleSetID,
	}
}

// sessionHolder lets the scaler acquire jobs through whichever session is current.
type sessionHolder struct {
	cur atomic.Pointer[scaleset.MessageSessionClient]
}

func (h *sessionHolder) set(s *scaleset.MessageSessionClient) { h.cur.Store(s) }

func (h *sessionHolder) AcquireJobs(ctx context.Context, ids []int64) ([]int64, error) {
	s := h.cur.Load()
	if s == nil {
		return nil, errors.New("no message session")
	}
	return s.AcquireJobs(ctx, ids)
}
