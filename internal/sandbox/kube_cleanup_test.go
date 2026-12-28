package sandbox

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type kubeTransport func(*http.Request) *http.Response

func (f kubeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r), nil }
func kubeReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Body: io.NopCloser(strings.NewReader(body))}
}
func testKube(t *testing.T, transport kubeTransport) *KubeLauncher {
	t.Helper()
	token := t.TempDir() + "/token"
	if err := os.WriteFile(token, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	l := newKubeLauncher(KubeOptions{Namespace: "ns", ScaleSetName: "gvx"}, Options{StopTimeout: 10 * time.Second}, &kubeAPI{base: "https://kube.test", tokenFile: token, client: &http.Client{Transport: transport}}, slog.New(slog.DiscardHandler))
	t.Cleanup(l.Close)
	return l
}

func TestPodStopRetriesUnavailableThenNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var deletes int
		l := testKube(t, func(r *http.Request) *http.Response {
			if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/namespaces/ns/pods/gvx-1" {
				deletes++
				if deletes == 1 {
					return kubeReply(http.StatusServiceUnavailable, "")
				}
				return kubeReply(http.StatusNotFound, "")
			}
			return kubeReply(http.StatusOK, `{"metadata":{"uid":"pod-1"},"status":{"phase":"Pending"}}`)
		})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h, err := l.Start(ctx, "gvx-1", "jit")
		if err != nil {
			t.Fatal(err)
		}
		go h.Stop()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if deletes != 2 {
			t.Errorf("pod DELETE calls = %d, want 2", deletes)
		}
		select {
		case <-h.Done():
		default:
			t.Error("Pod still occupies capacity after DELETE 404")
		}
	})
}

const runningPod = `{"metadata":{"uid":"pod-1"},"status":{"phase":"Running"}}`

func TestPodStopRetriesNextPollAndWaitsForExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var deletes []time.Duration
		start := time.Now()
		l := testKube(t, func(r *http.Request) *http.Response {
			if r.Method == http.MethodGet {
				if time.Since(start) > time.Minute {
					return kubeReply(404, "")
				}
				return kubeReply(200, runningPod)
			}
			var options struct {
				Preconditions      struct{ UID string }
				GracePeriodSeconds int
			}
			if err := json.NewDecoder(r.Body).Decode(&options); err != nil || options.Preconditions.UID != "pod-1" || options.GracePeriodSeconds != 10 {
				t.Errorf("delete options = %+v, err = %v", options, err)
			}
			deletes = append(deletes, time.Since(start))
			if len(deletes) <= 3 {
				return kubeReply(503, "")
			}
			return kubeReply(http.StatusAccepted, "")
		})
		h := l.trackPod(l.ctx, "gvx-1", "pod-1")
		var stops sync.WaitGroup
		for range 10 {
			stops.Go(h.Stop)
		}
		stops.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		want := []time.Duration{0, time.Second, 3 * time.Second, 3*time.Second + pollInterval}
		if !slices.Equal(deletes, want) {
			t.Fatalf("deletes = %v, want %v", deletes, want)
		}
		select {
		case <-h.Done():
			t.Fatal("released on accepted DELETE while Pod still runs")
		default:
		}
		time.Sleep(pollInterval)
		synctest.Wait()
		select {
		case <-h.Done():
		default:
			t.Fatal("missing Pod still occupies capacity")
		}
	})
}

func TestPodStopProtectsReplacementsAndHonorsPermanentErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"new UID", `{"metadata":{"uid":"replacement"}}`, 0},
		{"missing UID", `{"status":{"phase":"Running"}}`, 0},
		{"already terminating", `{"metadata":{"uid":"pod-1","deletionTimestamp":"now"}}`, 0},
		{"forbidden", runningPod, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var deletes int
				l := testKube(t, func(r *http.Request) *http.Response {
					if r.Method == http.MethodDelete {
						deletes++
						return kubeReply(403, "")
					}
					return kubeReply(200, tc.body)
				})
				h := l.trackPod(l.ctx, "gvx-1", "pod-1")
				h.Stop()
				time.Sleep(time.Minute)
				l.Close()
				if deletes != tc.want {
					t.Errorf("deletes = %d, want %d", deletes, tc.want)
				}
				select {
				case <-h.Done():
					if tc.name != "new UID" {
						t.Fatal("released without proof of exit")
					}
				default:
					if tc.name == "new UID" {
						t.Fatal("old Pod still counted after replacement")
					}
				}
			})
		})
	}
}

func TestCloseCancelsDeleteBackoffWithoutReportingExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		l := testKube(t, func(r *http.Request) *http.Response {
			if r.Method == http.MethodGet {
				return kubeReply(200, runningPod)
			}
			calls++
			return kubeReply(503, "")
		})
		h := l.trackPod(l.ctx, "gvx-1", "pod-1")
		h.Stop()
		synctest.Wait()
		start := time.Now()
		l.Close()
		if calls != 1 || time.Since(start) != 0 {
			t.Fatalf("Close waited %s, calls = %d", time.Since(start), calls)
		}
		select {
		case <-h.Done():
			t.Fatal("canceling the watch reported an exit")
		default:
		}
	})
}

func TestRecoverLimitsOwnershipAndSkipsTerminalPods(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var listed []podInfo
		var deleted []string
		l := testKube(t, func(r *http.Request) *http.Response {
			switch {
			case r.Method == http.MethodDelete:
				deleted = append(deleted, r.URL.Path)
				return kubeReply(200, "")
			case r.URL.Path == "/api/v1/namespaces/ns/pods":
				if !strings.Contains(r.URL.Query().Get("labelSelector"), labelScaleSet+"=gvx") {
					t.Error("missing scale set selector")
				}
				b, _ := json.Marshal(map[string]any{"items": listed})
				return kubeReply(200, string(b))
			default:
				return kubeReply(200, runningPod)
			}
		})
		l.kopts.RunnerGroup = "a"
		other := &KubeLauncher{kopts: KubeOptions{ScaleSetName: "gvx", RunnerGroup: "b"}}
		makePod := func(name, owner, phase string) podInfo {
			p := podInfo{Metadata: objectMeta{Name: name, Namespace: "ns", UID: "pod-1", Labels: l.labels(name), Annotations: map[string]string{annotationOwner: owner}}}
			p.Status.Phase = phase
			return p
		}
		foreign := makePod("elsewhere", l.owner(), "Running")
		foreign.Metadata.Namespace = "other"
		mismatched := makePod("wrong", l.owner(), "Running")
		mismatched.Metadata.Labels[labelRunner] = "someone-else"
		terminating := makePod("terminating", l.owner(), "Running")
		terminating.Metadata.DeletionTimestamp = new("now")
		listed = []podInfo{
			makePod("running", l.owner(), "Running"), makePod("legacy", "", "Pending"), terminating,
			makePod("finished", l.owner(), "Succeeded"), makePod("legacy-finished", "", "Failed"),
			makePod("other-group", other.owner(), "Running"), makePod("other-finished", other.owner(), "Failed"),
			foreign, mismatched,
		}
		handles, err := l.Recover(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, h := range handles {
			names = append(names, h.name)
		}
		if !slices.Equal(names, []string{"running", "legacy", "terminating"}) {
			t.Errorf("recovered = %v", names)
		}
		time.Sleep(2 * pollInterval)
		l.Close()
		if !slices.Equal(deleted, []string{"/api/v1/namespaces/ns/pods/finished"}) {
			t.Errorf("deleted = %v", deleted)
		}
	})
}
