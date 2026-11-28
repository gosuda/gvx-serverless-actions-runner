package sandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// KubeCacheDir is where runner Pods mount the gvx layer cache.
const KubeCacheDir = "/cache"

const (
	saDir          = "/var/run/secrets/kubernetes.io/serviceaccount"
	labelName      = "app.kubernetes.io/name"
	labelComponent = "app.kubernetes.io/component"
	labelScaleSet  = "gvx.gosuda.org/scale-set"
	labelRunner    = "gvx.gosuda.org/runner"
	jitSecretKey   = "jitconfig"
	pollInterval   = 3 * time.Second
	janitorEvery   = 30 * time.Second
	runnerUID      = 65532
)

// KubeOptions configures runner Pods.
type KubeOptions struct {
	Namespace       string
	Image           string
	ServiceAccount  string
	CPURequest      string
	MemoryRequest   string
	CPULimit        string
	MemoryLimit     string
	NodeSelector    map[string]string
	CacheHostPath   string
	PriorityClass   string
	RuntimeClass    string
	ImagePullPolicy string
	ScaleSetName    string
	Tolerations     []map[string]any
}

// KubeLauncher runs each runner as its own Pod through the Kubernetes REST API.
type KubeLauncher struct {
	kopts  KubeOptions
	opts   Options
	api    *kubeAPI
	logger *slog.Logger
	once   sync.Once
}

// NewKubeLauncher returns a launcher that uses the in-cluster service account.
func NewKubeLauncher(kopts KubeOptions, opts Options, logger *slog.Logger) (*KubeLauncher, error) {
	api, ns, err := inClusterAPI()
	if err != nil {
		return nil, err
	}
	if kopts.Namespace == "" {
		kopts.Namespace = ns
	}
	if kopts.Image == "" {
		return nil, errors.New("--kube-image is required with --backend=kubernetes")
	}
	if kopts.ImagePullPolicy == "" {
		kopts.ImagePullPolicy = "IfNotPresent"
	}
	return &KubeLauncher{kopts: kopts, opts: opts, api: api, logger: logger}, nil
}

// kubeHandle is a runner Pod.
type kubeHandle struct {
	l      *KubeLauncher
	name   string
	done   chan struct{}
	err    error
	stopMu sync.Once
}

func (h *kubeHandle) Done() <-chan struct{} { return h.done }
func (h *kubeHandle) Err() error            { return h.err }

// Stop deletes the Pod and waits until it is gone. The owned Secret goes with it.
func (h *kubeHandle) Stop() {
	h.stopMu.Do(func() {
		grace := int64(h.l.opts.StopTimeout / time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := h.l.api.deletePod(ctx, h.l.kopts.Namespace, h.name, grace); err != nil {
			h.l.logger.Warn("Delete runner Pod failed", slog.String("pod", h.name), slog.Any("error", err))
		}
	})
	<-h.done
}

// Start creates the JIT Secret and the runner Pod, then watches the Pod until it ends.
func (l *KubeLauncher) Start(ctx context.Context, name, jitConfig string) (*kubeHandle, error) {
	l.once.Do(func() { go l.janitor(context.WithoutCancel(ctx)) })
	podName := dnsName(name)
	ns := l.kopts.Namespace
	labels := l.labels(podName)

	secret := map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata":   map[string]any{"name": podName, "labels": labels},
		"type":       "Opaque",
		"stringData": map[string]string{jitSecretKey: jitConfig},
	}
	if _, err := l.api.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/secrets", secret); err != nil {
		return nil, fmt.Errorf("create JIT secret: %w", err)
	}
	podBody, err := l.api.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/pods", l.podSpec(podName, name, labels))
	if err != nil {
		_, _ = l.api.do(context.WithoutCancel(ctx), http.MethodDelete, "/api/v1/namespaces/"+ns+"/secrets/"+podName, nil)
		return nil, fmt.Errorf("create runner Pod: %w", err)
	}
	var pod struct {
		Metadata struct {
			UID string `json:"uid"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(podBody, &pod); err == nil && pod.Metadata.UID != "" {
		// Let the garbage collector delete the Secret together with the Pod.
		patch := map[string]any{"metadata": map[string]any{"ownerReferences": []map[string]any{{
			"apiVersion": "v1", "kind": "Pod", "name": podName, "uid": pod.Metadata.UID,
		}}}}
		if _, err := l.api.patch(ctx, "/api/v1/namespaces/"+ns+"/secrets/"+podName, patch); err != nil {
			l.logger.Warn("Set Secret owner failed", slog.String("pod", podName), slog.Any("error", err))
		}
	}

	h := &kubeHandle{l: l, name: podName, done: make(chan struct{})}
	go l.watch(ctx, h)
	return h, nil
}

// watch polls the Pod phase and deletes the Pod once its runner exits.
func (l *KubeLauncher) watch(ctx context.Context, h *kubeHandle) {
	defer close(h.done)
	ns := l.kopts.Namespace
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			h.stopMu.Do(func() {
				_ = l.api.deletePod(context.WithoutCancel(ctx), ns, h.name, int64(l.opts.StopTimeout/time.Second))
			})
			h.err = ctx.Err()
			return
		case <-t.C:
		}
		st, err := l.api.podStatus(ctx, ns, h.name)
		switch {
		case errors.Is(err, errNotFound):
			if h.err == nil {
				h.err = errors.New("pod deleted")
			}
			return
		case err != nil:
			l.logger.Debug("Read Pod status failed", slog.String("pod", h.name), slog.Any("error", err))
			continue
		}
		switch st.phase {
		case "Succeeded", "Failed":
			if st.phase == "Failed" {
				h.err = fmt.Errorf("pod failed: %s: %s", st.reason, l.api.podLogTail(ctx, ns, h.name))
			}
			_ = l.api.deletePod(context.WithoutCancel(ctx), ns, h.name, 0)
			return
		}
	}
}

// janitor deletes finished runner Pods of this scale set, such as Pods that a previous
// controller instance left behind while their jobs were still running.
func (l *KubeLauncher) janitor(ctx context.Context) {
	sel := url.QueryEscape(labelScaleSet + "=" + labelValue(l.kopts.ScaleSetName) + "," + labelComponent + "=runner")
	for {
		for _, phase := range []string{"Succeeded", "Failed"} {
			path := "/api/v1/namespaces/" + l.kopts.Namespace + "/pods?labelSelector=" + sel + "&fieldSelector=" + url.QueryEscape("status.phase="+phase)
			if _, err := l.api.do(ctx, http.MethodDelete, path, nil); err != nil {
				l.logger.Debug("Janitor sweep failed", slog.Any("error", err))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(janitorEvery):
		}
	}
}

func (l *KubeLauncher) labels(podName string) map[string]string {
	return map[string]string{
		labelName:      "gvx-actions-runner",
		labelComponent: "runner",
		labelScaleSet:  labelValue(l.kopts.ScaleSetName),
		labelRunner:    labelValue(podName),
	}
}

// podSpec builds the runner Pod. The container runs rungvx as an unprivileged user with
// every capability dropped. AppArmor is unconfined because the default container
// profile denies the ptrace calls of the gvx systrap platform; gvx confines the guest
// with its own seccomp and Landlock rules.
func (l *KubeLauncher) podSpec(podName, runnerName string, labels map[string]string) map[string]any {
	env := []map[string]any{
		{"name": JITConfigEnv, "valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": podName, "key": jitSecretKey}}},
		{"name": "HOME", "value": "/tmp"},
	}
	for _, kv := range l.opts.EnvFor("linux", "", nil) {
		k, v, _ := strings.Cut(kv, "=")
		env = append(env, map[string]any{"name": k, "value": v})
	}

	resources := map[string]any{}
	if req := quantities(l.kopts.CPURequest, l.kopts.MemoryRequest); len(req) > 0 {
		resources["requests"] = req
	}
	if lim := quantities(l.kopts.CPULimit, l.kopts.MemoryLimit); len(lim) > 0 {
		resources["limits"] = lim
	}

	cacheVolume := map[string]any{"name": "cache", "emptyDir": map[string]any{}}
	var initContainers []map[string]any
	if l.kopts.CacheHostPath != "" {
		cacheVolume = map[string]any{"name": "cache", "hostPath": map[string]any{"path": l.kopts.CacheHostPath, "type": "DirectoryOrCreate"}}
		// A new hostPath directory belongs to root; hand it to the runner UID once.
		initContainers = append(initContainers, map[string]any{
			"name":  "cache-owner",
			"image": l.kopts.Image,
			// Only entries with another owner are touched, so a warm cache costs one walk.
			"command": []string{"/bin/sh", "-c", fmt.Sprintf("find %s ! -user %d -exec chown %d:%d {} +", KubeCacheDir, runnerUID, runnerUID, runnerUID)},
			"securityContext": map[string]any{
				"runAsUser": 0, "runAsNonRoot": false, "allowPrivilegeEscalation": false,
				"capabilities":   map[string]any{"drop": []string{"ALL"}, "add": []string{"CHOWN"}},
				"seccompProfile": map[string]any{"type": "RuntimeDefault"},
			},
			"volumeMounts": []map[string]any{{"name": "cache", "mountPath": KubeCacheDir}},
		})
	}

	spec := map[string]any{
		"restartPolicy":                 "Never",
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": int64(l.opts.StopTimeout/time.Second) + 5,
		"securityContext": map[string]any{
			"runAsUser": runnerUID, "runAsGroup": runnerUID, "runAsNonRoot": true,
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []map[string]any{{
			"name":            "runner",
			"image":           l.kopts.Image,
			"imagePullPolicy": l.kopts.ImagePullPolicy,
			"command":         append([]string{"rungvx"}, l.opts.Args(runnerName)...),
			"env":             env,
			"resources":       resources,
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": false,
				"capabilities":             map[string]any{"drop": []string{"ALL"}},
				"appArmorProfile":          map[string]any{"type": "Unconfined"},
			},
			"volumeMounts": []map[string]any{{"name": "cache", "mountPath": KubeCacheDir}, {"name": "tmp", "mountPath": "/tmp"}},
		}},
		"volumes": []map[string]any{cacheVolume, {"name": "tmp", "emptyDir": map[string]any{}}},
	}
	if len(initContainers) > 0 {
		spec["initContainers"] = initContainers
	}
	if l.kopts.ServiceAccount != "" {
		spec["serviceAccountName"] = l.kopts.ServiceAccount
	}
	if len(l.kopts.NodeSelector) > 0 {
		spec["nodeSelector"] = l.kopts.NodeSelector
	}
	if len(l.kopts.Tolerations) > 0 {
		spec["tolerations"] = l.kopts.Tolerations
	}
	if l.kopts.PriorityClass != "" {
		spec["priorityClassName"] = l.kopts.PriorityClass
	}
	if l.kopts.RuntimeClass != "" {
		spec["runtimeClassName"] = l.kopts.RuntimeClass
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": podName, "labels": labels},
		"spec":     spec,
	}
}

func quantities(cpu, mem string) map[string]string {
	out := map[string]string{}
	if cpu != "" {
		out["cpu"] = cpu
	}
	if mem != "" {
		out["memory"] = mem
	}
	return out
}

var notDNS = regexp.MustCompile(`[^a-z0-9-]+`)

// dnsName turns a runner name into a valid Pod name.
func dnsName(s string) string {
	s = strings.Trim(notDNS.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 63 {
		s = strings.Trim(s[len(s)-63:], "-")
	}
	if s == "" {
		s = "runner"
	}
	return s
}

// labelValue turns s into a valid label value.
func labelValue(s string) string {
	s = strings.Trim(regexp.MustCompile(`[^A-Za-z0-9._-]+`).ReplaceAllString(s, "-"), "-._")
	if len(s) > 63 {
		s = strings.Trim(s[:63], "-._")
	}
	return s
}

// kubeAPI is a minimal Kubernetes REST client for the in-cluster service account.
type kubeAPI struct {
	base      string
	tokenFile string
	client    *http.Client
}

var errNotFound = errors.New("not found")

func inClusterAPI() (*kubeAPI, string, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, "", errors.New("--backend=kubernetes must run inside a cluster (KUBERNETES_SERVICE_HOST is unset)")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, "", fmt.Errorf("read service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, "", errors.New("parse service account CA")
	}
	ns, err := os.ReadFile(saDir + "/namespace")
	if err != nil {
		return nil, "", fmt.Errorf("read service account namespace: %w", err)
	}
	return &kubeAPI{
		base:      "https://" + net.JoinHostPort(host, port),
		tokenFile: saDir + "/token",
		client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}, strings.TrimSpace(string(ns)), nil
}

func (k *kubeAPI) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	return k.send(ctx, method, path, "application/json", body)
}

func (k *kubeAPI) patch(ctx context.Context, path string, body any) ([]byte, error) {
	return k.send(ctx, http.MethodPatch, path, "application/merge-patch+json", body)
}

func (k *kubeAPI) send(ctx context.Context, method, path, contentType string, body any) ([]byte, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+path, r)
	if err != nil {
		return nil, err
	}
	// Re-read the token on every call: projected tokens rotate.
	tok, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("read service account token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("Accept", "application/json, */*")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(b))
	}
	return b, nil
}

type podState struct{ phase, reason string }

func (k *kubeAPI) podStatus(ctx context.Context, ns, name string) (podState, error) {
	b, err := k.do(ctx, http.MethodGet, "/api/v1/namespaces/"+ns+"/pods/"+name, nil)
	if err != nil {
		return podState{}, err
	}
	var p struct {
		Status struct {
			Phase             string `json:"phase"`
			Reason            string `json:"reason"`
			ContainerStatuses []struct {
				State struct {
					Terminated *struct {
						ExitCode int    `json:"exitCode"`
						Reason   string `json:"reason"`
					} `json:"terminated"`
				} `json:"state"`
			} `json:"containerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return podState{}, err
	}
	st := podState{phase: p.Status.Phase, reason: p.Status.Reason}
	for _, c := range p.Status.ContainerStatuses {
		if t := c.State.Terminated; t != nil {
			st.reason = fmt.Sprintf("%s (exit %d)", t.Reason, t.ExitCode)
		}
	}
	return st, nil
}

// podLogTail returns the last lines of the runner container log for error reports.
func (k *kubeAPI) podLogTail(ctx context.Context, ns, name string) string {
	b, err := k.send(ctx, http.MethodGet, "/api/v1/namespaces/"+ns+"/pods/"+name+"/log?container=runner&tailLines=5", "", nil)
	if err != nil {
		return "log unavailable: " + err.Error()
	}
	return strings.Join(strings.Fields(strings.TrimSpace(string(b))), " ")
}

func (k *kubeAPI) deletePod(ctx context.Context, ns, name string, grace int64) error {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s?gracePeriodSeconds=%d", ns, name, grace)
	_, err := k.do(ctx, http.MethodDelete, path, map[string]any{"propagationPolicy": "Background"})
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}
