package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// KubeCacheDir is where runner Pods mount the gvx layer cache.
const KubeCacheDir = "/cache"

const (
	saDir               = "/var/run/secrets/kubernetes.io/serviceaccount"
	labelName           = "app.kubernetes.io/name"
	labelComponent      = "app.kubernetes.io/component"
	labelScaleSet       = "gvx.gosuda.org/scale-set"
	labelRunner         = "gvx.gosuda.org/runner"
	jitSecretKey        = "jitconfig"
	pollInterval        = 3 * time.Second
	annotationOwner     = "gvx.gosuda.org/owner"
	annotationAttempt   = "gvx.gosuda.org/attempt"
	annotationSecretUID = "gvx.gosuda.org/secret-uid"
	runnerUID           = 65532
)

// DefaultKubeStartupTimeout is an initial limit for scheduling and image pulls.
const DefaultKubeStartupTimeout = 5 * time.Minute

// KubeOptions configures runner Pods.
type KubeOptions struct {
	StartupTimeout  time.Duration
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
	RegistrationURL string
	RunnerGroup     string
	Tolerations     []map[string]any
}

// KubeLauncher runs each runner as its own Pod through the Kubernetes REST API.
type KubeLauncher struct {
	kopts  KubeOptions
	opts   Options
	api    *kubeAPI
	logger *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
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
	return newKubeLauncher(kopts, opts, api, logger), nil
}

func newKubeLauncher(kopts KubeOptions, opts Options, api *kubeAPI, logger *slog.Logger) *KubeLauncher {
	// A canceled create request must not also cancel observation of that Pod.
	ctx, cancel := context.WithCancel(context.Background())
	return &KubeLauncher{kopts: kopts, opts: opts, api: api, logger: logger, ctx: ctx, cancel: cancel}
}

// Close stops all Kubernetes API work. A canceled watch is not proof of Pod exit.
func (l *KubeLauncher) Close() {
	l.cancel()
	l.wg.Wait()
}

// A label alone can collide after sanitizing or truncating a scale set name.
func (l *KubeLauncher) owner() string {
	// The scale set SDK trims slashes before parsing its registration URL.
	return l.ownerFor(strings.Trim(l.kopts.RegistrationURL, "/"))
}

func (l *KubeLauncher) ownerFor(registrationURL string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(registrationURL+"\x00"+l.kopts.RunnerGroup+"\x00"+l.kopts.ScaleSetName)))
}

// Start creates the JIT Secret and the runner Pod, then watches the Pod until it ends.
func (l *KubeLauncher) Start(ctx context.Context, name, jitConfig string) (*kubeHandle, error) {
	podName := dnsName(name)
	ns := l.kopts.Namespace
	labels := l.labels(podName)
	ref := jitSecret{name: podName, attempt: rand.Text()}
	annotations := map[string]string{annotationOwner: l.owner(), annotationAttempt: ref.attempt}
	secret := map[string]any{
		"apiVersion": "v1", "kind": "Secret",
		"metadata":   map[string]any{"name": podName, "labels": labels, "annotations": annotations},
		"type":       "Opaque",
		"stringData": map[string]string{jitSecretKey: jitConfig},
	}
	body, err := l.api.requestSecret(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/secrets", secret)
	if err == nil {
		var m objectMeta
		m, err = secretMetadata(body, podName)
		if err == nil {
			ref.uid = m.UID
		}
	}
	if err != nil {
		cause := fmt.Errorf("create JIT secret: %w", err)
		if !createUncertain(err) {
			return nil, cause
		}
		return l.rollback(ref, nil, cause)
	}

	// Preserve identity across a restart between Pod creation and owner PATCH.
	annotations[annotationSecretUID] = ref.uid
	spec := l.podSpec(podName, name, labels)
	spec["metadata"].(map[string]any)["annotations"] = annotations
	podBody, err := l.api.do(ctx, http.MethodPost, "/api/v1/namespaces/"+ns+"/pods", spec)
	var pod podInfo
	if err == nil {
		if err = json.Unmarshal(podBody, &pod); err == nil && pod.Metadata.UID == "" {
			err = errors.New("missing Pod UID")
		}
	}
	// Start observing immediately. Even a terminal Pod may be the only
	// surviving record of an unlinked Secret if the controller restarts.
	h := &kubeHandle{name: podName, secretReady: make(chan struct{})}
	if err != nil {
		cause := fmt.Errorf("create runner Pod: %w", err)
		if !createUncertain(err) {
			return l.rollback(ref, nil, cause)
		}
		h.attempt = ref.attempt
		return l.rollback(ref, l.observe(l.ctx, h), cause)
	}

	h.uid = pod.Metadata.UID
	h.created = podCreationTime(pod.Metadata)
	l.observe(l.ctx, h)
	if err := l.setSecretOwner(ctx, ref, pod.Metadata.UID); err != nil {
		return l.rollback(ref, h, fmt.Errorf("set JIT Secret owner: %w", err))
	}
	close(h.secretReady)
	return h, nil
}

func createUncertain(err error) bool {
	status, ok := errors.AsType[*kubeError](err)
	return !errors.Is(err, errNotFound) && (!ok || status.code >= 500 || status.code == http.StatusRequestTimeout)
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

var (
	errNotFound         = errors.New("not found")
	errResponseTooLarge = errors.New("Kubernetes response exceeds 4 MiB")
)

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
	return k.send(ctx, method, path, "application/json", "application/json, */*", body)
}

func (k *kubeAPI) requestSecret(ctx context.Context, method, path string, body any) ([]byte, error) {
	contentType := "application/json"
	if method == http.MethodPatch {
		contentType = "application/json-patch+json"
	}
	return k.send(ctx, method, path, contentType, "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1", body)
}

func (k *kubeAPI) send(ctx context.Context, method, path, contentType, accept string, body any) ([]byte, error) {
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
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	const maxResponse = 4 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode >= 300 {
		return nil, &kubeError{method: method, path: path, code: resp.StatusCode}
	}
	if len(b) > maxResponse {
		return nil, errResponseTooLarge
	}
	return b, err
}

type kubeError struct {
	method, path string
	code         int
}

func (e *kubeError) Error() string {
	// API error bodies may echo a rejected Secret.
	return fmt.Sprintf("%s %s: %d %s", e.method, e.path, e.code, http.StatusText(e.code))
}

type podState struct {
	phase, reason string
	metadata      objectMeta
}

type containerStatus struct {
	Name  string `json:"name"`
	State struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
		Terminated *struct {
			ExitCode int    `json:"exitCode"`
			Reason   string `json:"reason"`
		} `json:"terminated"`
	} `json:"state"`
}

func (k *kubeAPI) podStatus(ctx context.Context, ns, name string) (podState, error) {
	b, err := k.do(ctx, http.MethodGet, "/api/v1/namespaces/"+ns+"/pods/"+name, nil)
	if err != nil {
		return podState{}, err
	}
	var p struct {
		Metadata objectMeta `json:"metadata"`
		Status   struct {
			Phase      string `json:"phase"`
			Reason     string `json:"reason"`
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
				Reason string `json:"reason"`
			} `json:"conditions"`
			InitContainerStatuses []containerStatus `json:"initContainerStatuses"`
			ContainerStatuses     []containerStatus `json:"containerStatuses"`
		} `json:"status"`
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return podState{}, err
	}
	st := podState{metadata: p.Metadata, phase: p.Status.Phase, reason: p.Status.Reason}
	if st.reason == "" {
		st.reason = st.phase
	}
	if st.phase == "Pending" {
		for _, condition := range p.Status.Conditions {
			if condition.Type == "PodScheduled" && condition.Status == "False" && condition.Reason != "" {
				st.reason = condition.Reason
				return st, nil
			}
		}
		for _, statuses := range [][]containerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
			for _, c := range statuses {
				if w := c.State.Waiting; w != nil && w.Reason != "" {
					st.reason = w.Reason
					return st, nil
				}
			}
		}
		return st, nil
	}
	// A failed init container can prevent the runner from starting at all.
	for i, statuses := range [][]containerStatus{p.Status.InitContainerStatuses, p.Status.ContainerStatuses} {
		for _, c := range statuses {
			t := c.State.Terminated
			if t == nil || i == 0 && t.ExitCode == 0 {
				continue
			}
			if t.Reason != "" {
				st.reason = t.Reason
			}
			st.reason = fmt.Sprintf("%s (exit %d)", st.reason, t.ExitCode)
			if i == 0 && c.Name != "" {
				st.reason = c.Name + ": " + st.reason
			}
			return st, nil
		}
	}
	return st, nil
}
