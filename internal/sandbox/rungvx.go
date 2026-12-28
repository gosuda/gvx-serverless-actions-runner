// Package sandbox starts GitHub Actions runners inside gvx sandboxes through the rungvx CLI.
//
// Each runner gets its own rungvx process. rungvx applies host self-lockdown before it
// enters the guest, so the controller never loads the gvx kernel in its own process.
package sandbox

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// JITConfigEnv is the runner input variable that carries the encoded JIT configuration.
const JITConfigEnv = "ACTIONS_RUNNER_INPUT_JITCONFIG"

// workDir is the runner work folder inside the actions-runner image.
const workDir = "/home/runner/_work"

// Options configures every sandbox that a Launcher starts.
type Options struct {
	RungvxPath   string
	Image        string
	CacheDir     string
	Memory       string
	CPUs         string
	PidsLimit    int
	WorkDiskSize string
	HostCACerts  bool
	ExtraArgs    []string
	StopTimeout  time.Duration
}

// Launcher starts runner sandboxes.
type Launcher struct {
	opts   Options
	logger *slog.Logger
}

// NewLauncher returns a Launcher for opts.
func NewLauncher(opts Options, logger *slog.Logger) *Launcher {
	if err := bindChildrenToController(); err != nil {
		logger.Warn("Sandboxes may outlive the controller", slog.Any("error", err))
	}
	if opts.StopTimeout <= 0 {
		opts.StopTimeout = 10 * time.Second
	}
	return &Launcher{opts: opts, logger: logger}
}

// Handle is a running sandbox.
type Handle struct {
	Name     string
	cmd      *exec.Cmd
	done     chan struct{}
	err      error
	stopTO   time.Duration
	stopOnce sync.Once
}

// Done is closed when the sandbox process exits.
func (h *Handle) Done() <-chan struct{} { return h.done }

// Err returns the exit error after Done is closed.
func (h *Handle) Err() error { return h.err }

// Stop sends SIGTERM to the sandbox process group, then SIGKILL after the stop timeout.
func (h *Handle) Stop() {
	h.StopContext(context.Background())
}

// StopContext bounds the grace period. The process waiter alone closes Done.
func (h *Handle) StopContext(ctx context.Context) {
	h.stopOnce.Do(func() {
		select {
		case <-h.done:
			return
		default:
		}
		signalGroup(h.cmd, syscall.SIGTERM)
		select {
		case <-h.done:
		case <-ctx.Done():
			signalGroup(h.cmd, syscall.SIGKILL)
		case <-time.After(h.stopTO):
			signalGroup(h.cmd, syscall.SIGKILL)
		}
	})
}

// Args returns the rungvx argument list for one runner. It never contains the JIT
// configuration, which travels through the environment so it stays out of ps output.
func (o Options) Args(name string) []string {
	args := []string{"run", "--name", name, "--hostname", name, "--pull", "missing", "--network", "nat"}
	if o.Memory != "" {
		args = append(args, "--memory", o.Memory)
	}
	if o.CPUs != "" {
		args = append(args, "--cpus", o.CPUs)
	}
	if o.PidsLimit > 0 {
		args = append(args, "--pids-limit", fmt.Sprint(o.PidsLimit))
	}
	if o.WorkDiskSize != "" {
		args = append(args, "--mount", fmt.Sprintf("type=volume,dst=%s,ephemeral,size=%s", workDir, o.WorkDiskSize))
	}
	if o.HostCACerts {
		args = append(args, "--host-ca-certs")
	}
	args = append(args, o.ExtraArgs...)
	args = append(args, "-e", JITConfigEnv, "-u", "runner", "-w", "/home/runner", o.Image)
	return append(args, "sh", "-c", o.entryScript())
}

// entryScript gives the runner user the disk-backed work volume, then replaces the shell
// with the runner. run.sh reads the JIT configuration from JITConfigEnv and exits after one job.
func (o Options) entryScript() string {
	var b strings.Builder
	if o.WorkDiskSize != "" {
		fmt.Fprintf(&b, "sudo -n chown runner:runner %s || exit 1; ", workDir)
	}
	b.WriteString("exec /home/runner/run.sh")
	return b.String()
}

// Env returns the environment of one rungvx process. It is minimal so controller
// secrets never reach the guest.
//
// The layer cache is selected through the variable that rungvx derives its default
// cache from: XDG_CACHE_HOME on Linux (rungvx keeps $XDG_CACHE_HOME/gvx) and
// LOCALAPPDATA on Windows (%LOCALAPPDATA%\gvx\cache). rungvx v0.28 run ignores
// -cache-dir for layers (gfire-sigs/gvx#297).
func (o Options) Env(jit string, base []string) []string {
	return o.EnvFor(goos, jit, base)
}

// EnvFor is Env for a sandbox host running targetOS, such as a Linux runner Pod
// created by a controller on another OS.
func (o Options) EnvFor(targetOS, jit string, base []string) []string {
	cacheVar := cacheEnvFor(targetOS)
	var env []string
	if jit != "" {
		env = append(env, JITConfigEnv+"="+jit)
	}
	if o.CacheDir != "" {
		env = append(env, cacheVar+"="+o.CacheDir)
	}
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if o.CacheDir != "" && sameEnvKey(k, cacheVar) {
			continue
		}
		if keepEnv(k) {
			env = append(env, kv)
		}
	}
	return env
}

// goos is the target OS of the environment rules; tests override it.
var goos = runtime.GOOS

func cacheEnvFor(os string) string {
	if os == "windows" {
		return "LOCALAPPDATA"
	}
	return "XDG_CACHE_HOME"
}

// keptEnv lists the variables rungvx may need. Windows adds the variables that
// Winsock, the TLS stack, and process creation read.
var keptEnv = map[string][]string{
	"": {"PATH", "HOME", "USER", "TMPDIR", "XDG_CACHE_HOME", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"},
	"windows": {"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "TEMP", "TMP", "USERPROFILE",
		"LOCALAPPDATA", "APPDATA", "ProgramData", "ProgramFiles", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE"},
}

func keepEnv(k string) bool {
	if strings.HasPrefix(strings.ToUpper(k), "GVX_") {
		return !strings.HasPrefix(strings.ToUpper(k), "GVX_RUNNER_")
	}
	for _, list := range [][]string{keptEnv[""], keptEnv[goos]} {
		for _, want := range list {
			if sameEnvKey(k, want) {
				return true
			}
		}
	}
	return false
}

// sameEnvKey compares variable names the way the OS does: Windows ignores case.
func sameEnvKey(a, b string) bool {
	if goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Start launches one runner sandbox. Cancellation prevents a new launch,
// but only the scaler can decide whether it is safe to stop a running job.
func (l *Launcher) Start(ctx context.Context, name, jitConfig string) (*Handle, error) {
	cmd := exec.Command(l.opts.RungvxPath, l.opts.Args(name)...)
	cmd.Env = l.opts.Env(jitConfig, os.Environ())
	cmd.Stdin = nil
	cmd.SysProcAttr = sysProcAttr()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start rungvx: %w", err)
	}

	h := &Handle{Name: name, cmd: cmd, done: make(chan struct{}), stopTO: l.opts.StopTimeout}
	logger := l.logger.With(slog.String("runner", name))
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		pipeLogs(out, logger)
	}()
	go func() {
		<-logDone
		h.err = cmd.Wait()
		close(h.done)
	}()
	return h, nil
}

// Pull warms the layer cache so the first job does not wait for the image download.
func (l *Launcher) Pull(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, l.opts.RungvxPath, "pull", l.opts.Image)
	cmd.Env = l.opts.Env("", os.Environ())
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("rungvx pull %s: %w: %s", l.opts.Image, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Version returns the first line of rungvx version, which also proves the binary runs.
func (l *Launcher) Version(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, l.opts.RungvxPath, "version")
	cmd.Env = l.opts.Env("", os.Environ())
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("rungvx version: %w: %s", err, ee.Stderr)
		}
		return "", fmt.Errorf("rungvx version: %w", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(line), nil
}

func pipeLogs(r io.Reader, logger *slog.Logger) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		// The actions-runner image prints its internal trace to stdout; keep only
		// the console lines (connected, running job, job result) at info level.
		if strings.HasPrefix(line, "[RUNNER ") || strings.HasPrefix(line, "[WORKER ") {
			logger.Debug(line)
			continue
		}
		logger.Info(line)
	}
}
