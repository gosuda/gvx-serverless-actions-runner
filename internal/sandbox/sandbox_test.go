package sandbox

import (
	"slices"
	"strings"
	"testing"
)

func TestArgsKeepTheJITConfigOutOfArgv(t *testing.T) {
	o := Options{Image: "img:1", Memory: "4g", CPUs: "2", WorkDiskSize: "20g", PidsLimit: 512, ExtraArgs: []string{"--host-dns", "1.1.1.1"}}
	args := o.Args("r-1")
	joined := strings.Join(args, " ")
	for _, want := range []string{"run --name r-1", "--memory 4g", "--cpus 2", "--pids-limit 512", "type=volume,dst=/home/runner/_work,ephemeral,size=20g", "--host-dns 1.1.1.1", "-e " + JITConfigEnv, "-u runner", "img:1 sh -c"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q lack %q", joined, want)
		}
	}
	if strings.Contains(joined, "-cache-dir") {
		t.Errorf("args %q pass -cache-dir; the cache travels through XDG_CACHE_HOME", joined)
	}
	if script := args[len(args)-1]; !strings.Contains(script, "chown runner:runner /home/runner/_work") || !strings.HasSuffix(script, "exec /home/runner/run.sh") {
		t.Errorf("entry script = %q", script)
	}
}

func TestArgsWithoutWorkDiskSkipChown(t *testing.T) {
	args := Options{Image: "img"}.Args("r")
	if s := args[len(args)-1]; s != "exec /home/runner/run.sh" {
		t.Errorf("entry script = %q", s)
	}
	if slices.Contains(args, "--memory") {
		t.Errorf("empty memory still passed: %v", args)
	}
}

func TestEnvDropsControllerSecrets(t *testing.T) {
	old := goos
	goos = "linux"
	t.Cleanup(func() { goos = old })
	base := []string{"PATH=/bin", "HOME=/h", "GITHUB_TOKEN=secret", "GVX_RUNNER_TOKEN=secret", "GVX_DEBUG_LOG=1", "XDG_CACHE_HOME=/old", "AWS_SECRET_ACCESS_KEY=x"}
	env := Options{CacheDir: "/cache"}.Env("jit", base)
	want := []string{JITConfigEnv + "=jit", "XDG_CACHE_HOME=/cache", "PATH=/bin", "HOME=/h", "GVX_DEBUG_LOG=1"}
	if !slices.Equal(env, want) {
		t.Errorf("env = %v, want %v", env, want)
	}
}

func TestDNSName(t *testing.T) {
	for in, want := range map[string]string{"My_Set-ab12": "my-set-ab12", "--x--": "x", "": "runner"} {
		if got := dnsName(in); got != want {
			t.Errorf("dnsName(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("a", 70) + "-1234abcd"
	if got := dnsName(long); len(got) > 63 || !strings.HasSuffix(got, "1234abcd") {
		t.Errorf("dnsName(long) = %q", got)
	}
}

func TestPodSpecIsUnprivileged(t *testing.T) {
	l := &KubeLauncher{kopts: KubeOptions{Image: "ctrl:1", ScaleSetName: "gvx", CPURequest: "2", MemoryRequest: "4Gi"}, opts: Options{Image: "runner:1", CacheDir: KubeCacheDir, StopTimeout: 10e9}}
	pod := l.podSpec("gvx-1", "gvx-1", l.labels("gvx-1"))
	spec := pod["spec"].(map[string]any)
	if spec["automountServiceAccountToken"] != false {
		t.Error("service account token is mounted")
	}
	c := spec["containers"].([]map[string]any)[0]
	sc := c["securityContext"].(map[string]any)
	if sc["allowPrivilegeEscalation"] != false {
		t.Error("privilege escalation allowed")
	}
	if _, ok := sc["privileged"]; ok {
		t.Error("privileged set")
	}
	env := c["env"].([]map[string]any)
	if env[0]["name"] != JITConfigEnv || env[0]["valueFrom"] == nil {
		t.Errorf("JIT config not from a Secret: %v", env[0])
	}
	if cmd := c["command"].([]string); cmd[0] != "rungvx" || !slices.Contains(cmd, "runner:1") {
		t.Errorf("command = %v", cmd)
	}
	if _, ok := spec["initContainers"]; ok {
		t.Error("emptyDir cache needs no init container")
	}
}

func TestEnvOnWindowsKeepsSystemVariablesAndUsesLocalAppData(t *testing.T) {
	old := goos
	goos = "windows"
	t.Cleanup(func() { goos = old })
	base := []string{`Path=C:\Windows`, `SystemRoot=C:\Windows`, `LOCALAPPDATA=C:\Users\a\AppData\Local`, `TEMP=C:\t`, "GITHUB_TOKEN=secret", "gvx_runner_token=secret"}
	env := Options{CacheDir: `C:\cache`}.Env("jit", base)
	want := []string{JITConfigEnv + "=jit", `LOCALAPPDATA=C:\cache`, `Path=C:\Windows`, `SystemRoot=C:\Windows`, `TEMP=C:\t`}
	if !slices.Equal(env, want) {
		t.Errorf("env = %v, want %v", env, want)
	}
	// Runner Pods are Linux even when the controller is not.
	if pod := (Options{CacheDir: KubeCacheDir}).EnvFor("linux", "", nil); !slices.Equal(pod, []string{"XDG_CACHE_HOME=" + KubeCacheDir}) {
		t.Errorf("pod env = %v", pod)
	}
}
