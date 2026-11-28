package config

import (
	"strings"
	"testing"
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
