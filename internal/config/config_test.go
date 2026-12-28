package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseReadsEnvAndFlagsWin(t *testing.T) {
	c, err := Parse([]string{"--max-runners", "8"}, env(map[string]string{
		"GVX_RUNNER_URL": "https://github.com/o/r", "GVX_RUNNER_NAME": "gvx", "GVX_RUNNER_MAX_RUNNERS": "2",
		"GVX_RUNNER_LABELS": "a, b,gvx", "GITHUB_TOKEN": "t", "GVX_RUNNER_KUBE_NODE_SELECTOR": "k=v",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxRunners != 8 || c.MinRunners != 0 || c.Token != "t" || c.KubeNodeSelector["k"] != "v" {
		t.Errorf("got %+v", c)
	}
	var names []string
	for _, l := range c.ScaleSetLabels() {
		names = append(names, l.Name)
	}
	if strings.Join(names, ",") != "gvx,a,b" {
		t.Errorf("labels = %v", names)
	}
}

func TestParseRejects(t *testing.T) {
	base := map[string]string{"GVX_RUNNER_URL": "https://github.com/o", "GVX_RUNNER_NAME": "n", "GITHUB_TOKEN": "t"}
	for name, extra := range map[string][]string{
		"no url":     {"--url", ""},
		"min > max":  {"--min-runners", "5", "--max-runners", "2"},
		"backend":    {"--backend", "docker"},
		"bad cpus":   {"--runner-cpus", "two"},
		"bad select": {"--kube-node-selector", "novalue"},
	} {
		if _, err := Parse(extra, env(base)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if _, err := Parse(nil, env(map[string]string{"GVX_RUNNER_URL": "https://github.com/o", "GVX_RUNNER_NAME": "n"})); err == nil {
		t.Error("missing credentials accepted")
	}
}

func TestKubeStartupTimeout(t *testing.T) {
	settings := map[string]string{"GVX_RUNNER_URL": "https://github.com/o/r", "GVX_RUNNER_NAME": "n", "GITHUB_TOKEN": "t", "GVX_RUNNER_BACKEND": "kubernetes"}
	parse := func(want time.Duration, args ...string) {
		t.Helper()
		c, err := Parse(args, env(settings))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.KubeOptions().StartupTimeout; got != want {
			t.Errorf("startup timeout = %s, want %s", got, want)
		}
	}
	parse(5 * time.Minute)
	settings["GVX_RUNNER_KUBE_STARTUP_TIMEOUT"] = "7m"
	parse(7 * time.Minute)
	parse(90*time.Second, "--kube-startup-timeout=90s")
	for _, invalid := range []string{"0", "-1s"} {
		if _, err := Parse([]string{"--kube-startup-timeout=" + invalid}, env(settings)); err == nil {
			t.Errorf("accepted timeout %q", invalid)
		}
	}
}

func TestKubeQuantity(t *testing.T) {
	for in, want := range map[string]string{"4g": "4Gi", "512m": "512Mi", "1024": "1024", "2G": "2Gi"} {
		if got := kubeQuantity(in); got != want {
			t.Errorf("kubeQuantity(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseTrimsCredentialWhitespace(t *testing.T) {
	c, err := Parse(nil, env(map[string]string{
		"GVX_RUNNER_URL": "https://github.com/o/r", "GVX_RUNNER_NAME": "n", "GVX_RUNNER_TOKEN": "ghp_x\n",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "ghp_x" {
		t.Errorf("token = %q, want the trailing newline trimmed", c.Token)
	}
}

func TestEnvFileFeedsDefaultsAndLosesToEnvAndFlags(t *testing.T) {
	path := t.TempDir() + "/r.env"
	content := "\ufeff# comment\r\nexport GVX_RUNNER_URL=https://github.com/o/r\r\nGVX_RUNNER_NAME=\"from-file\"\r\n\r\nGVX_RUNNER_TOKEN='tok'\r\nGVX_RUNNER_MAX_RUNNERS=3\r\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Parse([]string{"--env-file", path, "--max-runners", "7"}, env(map[string]string{"GVX_RUNNER_NAME": "from-env"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.RegistrationURL != "https://github.com/o/r" || c.Token != "tok" {
		t.Errorf("file values not applied: %+v", c)
	}
	if c.ScaleSetName != "from-env" {
		t.Errorf("name = %q, want the process environment to win", c.ScaleSetName)
	}
	if c.MaxRunners != 7 {
		t.Errorf("max runners = %d, want the flag to win", c.MaxRunners)
	}
	if _, err := Parse(nil, env(map[string]string{"GVX_RUNNER_ENV_FILE": path})); err != nil {
		t.Errorf("GVX_RUNNER_ENV_FILE: %v", err)
	}
}

func TestEnvFileRejectsBadLines(t *testing.T) {
	path := t.TempDir() + "/bad.env"
	if err := os.WriteFile(path, []byte("JUSTAKEY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse([]string{"--env-file=" + path}, env(nil)); err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Errorf("err = %v, want a line number", err)
	}
}

func TestKubeRequestsAreNotInferred(t *testing.T) {
	c, err := Parse(nil, env(map[string]string{"GVX_RUNNER_URL": "https://github.com/o/r", "GVX_RUNNER_NAME": "n", "GITHUB_TOKEN": "t"}))
	if err != nil {
		t.Fatal(err)
	}
	if k := c.KubeOptions(); k.CPURequest != "" || k.MemoryRequest != "" {
		t.Errorf("requests = %q/%q, want empty unless set", k.CPURequest, k.MemoryRequest)
	}
}
