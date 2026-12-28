// Package config parses controller settings from flags and environment variables.
package config

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/sandbox"
)

// EnvPrefix is prepended to the upper-cased flag name to form its environment variable.
// For example, --max-runners reads GVX_RUNNER_MAX_RUNNERS.
const EnvPrefix = "GVX_RUNNER_"

// Sandbox backends.
const (
	// BackendLocal runs each runner as a rungvx child process of the controller.
	BackendLocal = "local"
	// BackendKubernetes runs each runner as its own short-lived Pod, so an idle
	// cluster holds no runner resource requests.
	BackendKubernetes = "kubernetes"
)

// Config holds every setting of the controller.
type Config struct {
	// GitHub registration.
	RegistrationURL      string
	ScaleSetName         string
	Labels               []string
	RunnerGroup          string
	DeleteScaleSetOnExit bool

	// Credentials. A GitHub App is preferred over a personal access token.
	Token             string
	AppClientID       string
	AppInstallationID int64
	AppPrivateKey     string
	appPrivateKeyFile string
	tokenFile         string

	// Scaling.
	MinRunners int
	MaxRunners int
	IdleGrace  time.Duration

	// Sandbox.
	RungvxPath   string
	RunnerImage  string
	CacheDir     string
	RunnerMemory string
	RunnerCPUs   string
	PidsLimit    int
	WorkDiskSize string
	HostCACerts  bool
	PrePull      bool
	ExtraArgs    []string
	StopTimeout  time.Duration

	// Backend selection and Kubernetes pod settings.
	Backend             string
	KubeStartupTimeout  time.Duration
	KubeNamespace       string
	KubeImage           string
	KubeServiceAccount  string
	KubeCPURequest      string
	KubeMemoryRequest   string
	KubeCPULimit        string
	KubeMemoryLimit     string
	KubeNodeSelector    map[string]string
	KubeCacheHostPath   string
	KubePriorityClass   string
	KubeRuntimeClass    string
	KubeImagePullPolicy string
	KubeTolerations     []map[string]any

	// Operations.
	HealthAddr string
	LogLevel   string
	LogFormat  string
	LogFile    string
}

// Parse reads flags from args, falling back to environment variables from getenv.
func Parse(args []string, getenv func(string) string) (*Config, error) {
	c := &Config{}
	fs := flag.NewFlagSet("gvx-actions-runner", flag.ContinueOnError)

	var labels, extraArgs string
	fs.StringVar(&c.RegistrationURL, "url", "", "REQUIRED: repository, organization, or enterprise URL to register the scale set in (https://github.com/OWNER[/REPO])")
	fs.StringVar(&c.ScaleSetName, "name", "", "REQUIRED: scale set name; workflows target it with runs-on")
	fs.StringVar(&labels, "labels", "", "comma-separated extra labels (defaults to the scale set name)")
	fs.StringVar(&c.RunnerGroup, "runner-group", scaleset.DefaultRunnerGroup, "runner group of the scale set")
	fs.BoolVar(&c.DeleteScaleSetOnExit, "delete-scale-set-on-exit", false, "delete the scale set when the controller stops")

	fs.StringVar(&c.Token, "token", "", "personal access token (prefer --token-file or a GitHub App)")
	fs.StringVar(&c.tokenFile, "token-file", "", "file holding a personal access token")
	fs.StringVar(&c.AppClientID, "app-client-id", "", "GitHub App client ID")
	fs.Int64Var(&c.AppInstallationID, "app-installation-id", 0, "GitHub App installation ID")
	fs.StringVar(&c.AppPrivateKey, "app-private-key", "", "GitHub App private key (PEM)")
	fs.StringVar(&c.appPrivateKeyFile, "app-private-key-file", "", "file holding the GitHub App private key (PEM)")

	fs.IntVar(&c.MinRunners, "min-runners", 0, "runners kept warm while no job waits (0 means pure on-demand)")
	fs.IntVar(&c.MaxRunners, "max-runners", 4, "upper bound of concurrent runner sandboxes")
	fs.DurationVar(&c.IdleGrace, "idle-grace", 2*time.Minute, "age before a surplus idle runner may be removed")

	fs.StringVar(&c.RungvxPath, "rungvx", "rungvx", "path to the rungvx binary")
	fs.StringVar(&c.RunnerImage, "runner-image", "ghcr.io/actions/actions-runner:latest", "OCI image that holds the actions runner in /home/runner")
	fs.StringVar(&c.CacheDir, "cache-dir", "", "gvx layer cache directory (rungvx default when empty)")
	fs.StringVar(&c.RunnerMemory, "runner-memory", "4g", "memory cap of each runner sandbox (empty means host RAM)")
	fs.StringVar(&c.RunnerCPUs, "runner-cpus", "2", "CPU cap of each runner sandbox (empty means all host CPUs)")
	fs.IntVar(&c.PidsLimit, "pids-limit", 0, "task cap of each runner sandbox (0 means unlimited)")
	fs.StringVar(&c.WorkDiskSize, "work-disk-size", "20g", "size cap of the disk-backed ephemeral _work volume (empty keeps _work in memory)")
	fs.BoolVar(&c.HostCACerts, "host-ca-certs", false, "inject host root CA certificates into each sandbox")
	fs.BoolVar(&c.PrePull, "pre-pull", true, "pull the runner image into the cache at startup")
	fs.StringVar(&extraArgs, "extra-rungvx-args", "", "space-separated extra flags for rungvx run")
	fs.DurationVar(&c.StopTimeout, "stop-timeout", 10*time.Second, "time between SIGTERM and SIGKILL when stopping a sandbox")

	var nodeSelector string
	fs.StringVar(&c.Backend, "backend", BackendLocal, "sandbox backend: local (rungvx child processes) or kubernetes (one Pod per runner)")
	fs.DurationVar(&c.KubeStartupTimeout, "kube-startup-timeout", sandbox.DefaultKubeStartupTimeout, "time for a runner Pod to reach Running, including scheduling and image pulls")
	fs.StringVar(&c.KubeNamespace, "kube-namespace", "", "namespace of runner Pods (defaults to the controller's namespace)")
	fs.StringVar(&c.KubeImage, "kube-image", "", "image of runner Pods; it must contain rungvx (defaults to the controller image)")
	fs.StringVar(&c.KubeServiceAccount, "kube-service-account", "", "service account of runner Pods (its token is never mounted)")
	fs.StringVar(&c.KubeCPURequest, "kube-cpu-request", "", "CPU request of runner Pods (empty: Kubernetes copies the limit, or sets none)")
	fs.StringVar(&c.KubeMemoryRequest, "kube-memory-request", "", "memory request of runner Pods (empty: Kubernetes copies the limit, or sets none)")
	fs.StringVar(&c.KubeCPULimit, "kube-cpu-limit", "", "CPU limit of runner Pods")
	fs.StringVar(&c.KubeMemoryLimit, "kube-memory-limit", "", "memory limit of runner Pods")
	fs.StringVar(&nodeSelector, "kube-node-selector", "", "comma-separated key=value node selector of runner Pods")
	fs.StringVar(&c.KubeCacheHostPath, "kube-cache-host-path", "", "node directory that keeps the gvx layer cache warm across runner Pods (empty uses an emptyDir)")
	fs.StringVar(&c.KubePriorityClass, "kube-priority-class", "", "priority class of runner Pods")
	fs.StringVar(&c.KubeRuntimeClass, "kube-runtime-class", "", "runtime class of runner Pods")
	var tolerations string
	fs.StringVar(&tolerations, "kube-tolerations", "", "JSON array of tolerations for runner Pods")
	fs.StringVar(&c.KubeImagePullPolicy, "kube-image-pull-policy", "IfNotPresent", "image pull policy of runner Pods")

	fs.StringVar(&c.HealthAddr, "health-addr", "", "listen address of /healthz, /readyz and /metrics (empty disables)")
	fs.StringVar(&c.LogLevel, "log-level", "info", "log level: debug, info, warn, error")
	fs.StringVar(&c.LogFormat, "log-format", "text", "log format: text or json")
	fs.StringVar(&c.LogFile, "log-file", "", "append logs to this file instead of stderr (Windows services)")
	var envFile string
	fs.StringVar(&envFile, "env-file", "", "KEY=VALUE file read before the environment; process variables and flags win")

	path := envFileArg(args, getenv)
	if path != "" {
		file, err := readEnvFile(path)
		if err != nil {
			return nil, err
		}
		getenv = layered(getenv, file)
	}
	if err := applyEnv(fs, getenv); err != nil {
		return nil, err
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}

	c.Labels = splitList(labels, ",")
	c.ExtraArgs = strings.Fields(extraArgs)
	sel, err := parseMap(nodeSelector)
	if err != nil {
		return nil, fmt.Errorf("--kube-node-selector: %w", err)
	}
	c.KubeNodeSelector = sel
	if tolerations != "" {
		if err := json.Unmarshal([]byte(tolerations), &c.KubeTolerations); err != nil {
			return nil, fmt.Errorf("--kube-tolerations: %w", err)
		}
	}
	if c.Token == "" {
		c.Token = getenv("GITHUB_TOKEN")
	}
	if err := c.loadSecretFiles(); err != nil {
		return nil, err
	}
	// Secrets mounted from files or created with --from-file often end in a newline,
	// which is invalid in an HTTP header.
	c.Token = strings.TrimSpace(c.Token)
	c.AppClientID = strings.TrimSpace(c.AppClientID)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// applyEnv sets each flag from its environment variable before command-line parsing,
// so explicit flags still win.
func applyEnv(fs *flag.FlagSet, getenv func(string) string) error {
	var errs []error
	fs.VisitAll(func(f *flag.Flag) {
		key := EnvPrefix + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		v, ok := lookup(getenv, key)
		if !ok {
			return
		}
		if err := f.Value.Set(v); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
	})
	return errors.Join(errs...)
}

func lookup(getenv func(string) string, key string) (string, bool) {
	v := getenv(key)
	return v, v != ""
}

func (c *Config) loadSecretFiles() error {
	if c.tokenFile != "" {
		b, err := os.ReadFile(c.tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		c.Token = strings.TrimSpace(string(b))
	}
	if c.appPrivateKeyFile != "" {
		b, err := os.ReadFile(c.appPrivateKeyFile)
		if err != nil {
			return fmt.Errorf("read app private key file: %w", err)
		}
		c.AppPrivateKey = string(b)
	}
	return nil
}

// GitHubApp returns the GitHub App credential.
func (c *Config) GitHubApp() scaleset.GitHubAppAuth {
	return scaleset.GitHubAppAuth{
		ClientID:       c.AppClientID,
		InstallationID: c.AppInstallationID,
		PrivateKey:     c.AppPrivateKey,
	}
}

// UsesGitHubApp reports whether complete GitHub App credentials are configured.
func (c *Config) UsesGitHubApp() bool {
	app := c.GitHubApp()
	return app.Validate() == nil
}

// Validate reports the first invalid setting.
func (c *Config) Validate() error {
	u, err := url.ParseRequestURI(c.RegistrationURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("--url must be a full URL such as https://github.com/OWNER/REPO, got %q", c.RegistrationURL)
	}
	if c.ScaleSetName == "" {
		return errors.New("--name is required")
	}
	if !c.UsesGitHubApp() && c.Token == "" {
		return errors.New("credentials are required: set a GitHub App (client ID, installation ID, private key) or a token")
	}
	if c.MinRunners < 0 || c.MaxRunners < 1 {
		return fmt.Errorf("need min-runners >= 0 and max-runners >= 1, got %d and %d", c.MinRunners, c.MaxRunners)
	}
	if c.MaxRunners < c.MinRunners {
		return fmt.Errorf("max-runners (%d) is below min-runners (%d)", c.MaxRunners, c.MinRunners)
	}
	if c.RunnerGroup == "" {
		return errors.New("--runner-group must not be empty")
	}
	if c.RunnerImage == "" || c.RungvxPath == "" {
		return errors.New("--runner-image and --rungvx must not be empty")
	}
	if c.Backend != BackendLocal && c.Backend != BackendKubernetes {
		return fmt.Errorf("--backend must be %q or %q, got %q", BackendLocal, BackendKubernetes, c.Backend)
	}
	if c.Backend == BackendKubernetes && c.KubeStartupTimeout <= 0 {
		return errors.New("--kube-startup-timeout must be positive")
	}
	if c.PidsLimit < 0 {
		return fmt.Errorf("--pids-limit must be >= 0, got %d", c.PidsLimit)
	}
	if c.RunnerCPUs != "" {
		if _, err := strconv.ParseFloat(c.RunnerCPUs, 64); err != nil {
			return fmt.Errorf("--runner-cpus: %w", err)
		}
	}
	return nil
}

// ScaleSetLabels returns the labels of the scale set. The scale set name is always included.
func (c *Config) ScaleSetLabels() []scaleset.Label {
	seen := map[string]bool{c.ScaleSetName: true}
	labels := []scaleset.Label{{Name: c.ScaleSetName}}
	for _, l := range c.Labels {
		if seen[l] {
			continue
		}
		seen[l] = true
		labels = append(labels, scaleset.Label{Name: l})
	}
	return labels
}

var (
	logOnce sync.Once
	logOut  io.Writer = os.Stderr
)

// Logger builds the structured logger. With --log-file, every logger appends to the
// same file; if the file cannot be opened, logs stay on stderr.
func (c *Config) Logger() *slog.Logger {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(c.LogLevel)); err != nil {
		lvl = slog.LevelInfo
	}
	logOnce.Do(func() {
		if c.LogFile == "" {
			return
		}
		f, err := os.OpenFile(c.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gvx-actions-runner: open log file: %v\n", err)
			return
		}
		logOut = f
	})
	opts := &slog.HandlerOptions{Level: lvl}
	if c.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(logOut, opts))
	}
	return slog.New(slog.NewTextHandler(logOut, opts))
}

// envFileArg finds --env-file before flag parsing so the file can feed defaults.
func envFileArg(args []string, getenv func(string) string) string {
	for i, a := range args {
		for _, name := range []string{"-env-file", "--env-file"} {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				return v
			}
		}
	}
	return getenv(EnvPrefix + "ENV_FILE")
}

// readEnvFile parses KEY=VALUE lines. Blank lines, # comments, an optional
// "export " prefix, and matching outer quotes are accepted, as in systemd and Docker.
func readEnvFile(path string) (map[string]string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read env file: %w", err)
	}
	out := map[string]string{}
	for n, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%s:%d: want KEY=VALUE", path, n+1)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out, nil
}

// layered returns getenv, falling back to the env file for unset variables.
func layered(getenv func(string) string, file map[string]string) func(string) string {
	return func(k string) string {
		if v := getenv(k); v != "" {
			return v
		}
		return file[k]
	}
}

// SandboxOptions returns the rungvx settings shared by both backends.
func (c *Config) SandboxOptions() sandbox.Options {
	o := sandbox.Options{
		RungvxPath:   c.RungvxPath,
		Image:        c.RunnerImage,
		CacheDir:     c.CacheDir,
		Memory:       c.RunnerMemory,
		CPUs:         c.RunnerCPUs,
		PidsLimit:    c.PidsLimit,
		WorkDiskSize: c.WorkDiskSize,
		HostCACerts:  c.HostCACerts,
		ExtraArgs:    c.ExtraArgs,
		StopTimeout:  c.StopTimeout,
	}
	if c.Backend == BackendKubernetes {
		// Runner Pods mount the cache at a fixed path.
		o.CacheDir = sandbox.KubeCacheDir
	}
	return o
}

// KubeOptions returns the runner Pod settings.
func (c *Config) KubeOptions() sandbox.KubeOptions {
	return sandbox.KubeOptions{
		StartupTimeout:  c.KubeStartupTimeout,
		Namespace:       c.KubeNamespace,
		Image:           c.KubeImage,
		ServiceAccount:  c.KubeServiceAccount,
		CPURequest:      c.KubeCPURequest,
		MemoryRequest:   c.KubeMemoryRequest,
		CPULimit:        c.KubeCPULimit,
		MemoryLimit:     c.KubeMemoryLimit,
		NodeSelector:    c.KubeNodeSelector,
		CacheHostPath:   c.KubeCacheHostPath,
		PriorityClass:   c.KubePriorityClass,
		RuntimeClass:    c.KubeRuntimeClass,
		ImagePullPolicy: c.KubeImagePullPolicy,
		Tolerations:     c.KubeTolerations,
		ScaleSetName:    c.ScaleSetName,
		RegistrationURL: c.RegistrationURL,
		RunnerGroup:     c.RunnerGroup,
	}
}

// kubeQuantity converts a rungvx size such as 4g into a Kubernetes quantity such as 4Gi.
func kubeQuantity(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	suffix := map[byte]string{'k': "Ki", 'm': "Mi", 'g': "Gi", 't': "Ti"}
	last := strings.ToLower(s[len(s)-1:])[0]
	if q, ok := suffix[last]; ok {
		return s[:len(s)-1] + q
	}
	if last == 'b' {
		return s[:len(s)-1]
	}
	return s
}

func parseMap(s string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range splitList(s, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("want key=value, got %q", kv)
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, nil
}

func splitList(s, sep string) []string {
	var out []string
	for _, p := range strings.Split(s, sep) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
