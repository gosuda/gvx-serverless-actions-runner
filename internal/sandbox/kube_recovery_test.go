package sandbox

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

type recoveryAPI struct {
	starts, removals atomic.Int32
}

func (a *recoveryAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: int(a.starts.Add(1)), Name: s.Name}}, nil
}
func (a *recoveryAPI) RemoveRunner(context.Context, int64) error { a.removals.Add(1); return nil }

// Simulate a controller replacement after an accepted DELETE outlives the
// shutdown budget. No live Kubernetes or GitHub resources are involved.
func TestRestartWaitsForInventoryAndConfirmedPodExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var pod podInfo
		var gone atomic.Bool
		var lists, creates, deletes atomic.Int32
		api := &recoveryAPI{}
		transport := func(r *http.Request) *http.Response {
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pods"):
				if creates.Add(1) == 1 {
					if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
						t.Error(err)
					}
					pod.Metadata.Namespace = "ns"
					pod.Metadata.UID = "pod-1"
					pod.Status.Phase = "Running"
					return kubeReply(201, runningPod)
				}
				return kubeReply(201, `{"metadata":{"uid":"pod-2"}}`)
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
				switch lists.Add(1) {
				case 1:
					return kubeReply(503, "")
				case 2:
					return kubeReply(200, `{"items":[],"metadata":{"continue":"next page"}}`)
				case 3:
					if r.URL.Query().Get("continue") != "next page" {
						t.Error("did not request continuation page")
					}
					return kubeReply(503, "")
				default:
					if r.URL.Query().Get("continue") != "" {
						t.Error("retry used partial inventory")
					}
					b, _ := json.Marshal(map[string]any{"items": []podInfo{pod}})
					return kubeReply(200, string(b))
				}
			case r.Method == http.MethodDelete:
				deletes.Add(1)
				if gone.Load() {
					return kubeReply(404, "")
				}
				return kubeReply(202, "")
			case r.Method == http.MethodGet:
				if !strings.HasSuffix(r.URL.Path, "/"+pod.Metadata.Name) {
					return kubeReply(200, `{"metadata":{"uid":"pod-2"}}`)
				}
				if gone.Load() {
					return kubeReply(404, "")
				}
				return kubeReply(200, runningPod)
			default:
				return kubeReply(200, `{"metadata":{"uid":"secret"}}`)
			}
		}
		start := func(l *KubeLauncher, existing []scaler.Sandbox) *scaler.Scaler {
			s := scaler.New(t.Context(), scaler.Config{ScaleSetName: "gvx", MinRunners: 1, MaxRunners: 1, Existing: existing, API: api, Start: func(ctx context.Context, name, jit string) (scaler.Sandbox, error) {
				return l.Start(ctx, name, jit)
			}})
			if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}); err != nil {
				t.Error(err)
			}
			return s
		}
		first := testKube(t, transport)
		controller := start(first, nil)
		before := time.Now()
		controller.Shutdown(context.Background())
		first.Close()
		if time.Since(before) != 75*time.Second || deletes.Load() != 1 || api.removals.Load() != 1 {
			t.Fatalf("shutdown took %v, deletes=%d removals=%d", time.Since(before), deletes.Load(), api.removals.Load())
		}

		second := testKube(t, transport)
		ready := make(chan *scaler.Scaler, 1)
		go func() {
			pods, err := second.Recover(t.Context())
			if err != nil {
				t.Error(err)
			}
			var existing []scaler.Sandbox
			for _, h := range pods {
				existing = append(existing, h)
			}
			ready <- start(second, existing)
		}()
		synctest.Wait()
		if lists.Load() != 1 || api.starts.Load() != 1 {
			t.Fatal("admitted runner without inventory")
		}
		time.Sleep(pollInterval)
		synctest.Wait()
		if lists.Load() != 3 || api.starts.Load() != 1 {
			t.Fatal("admitted runner on partial inventory")
		}
		restarted := <-ready
		defer restarted.Shutdown(context.Background())
		time.Sleep(time.Minute)
		synctest.Wait()
		if st := restarted.Stats(); st.Draining != 1 || api.starts.Load() != 1 || deletes.Load() != 1 {
			t.Fatalf("old Pod still running: stats=%+v starts=%d deletes=%d", st, api.starts.Load(), deletes.Load())
		}
		gone.Store(true)
		time.Sleep(pollInterval)
		synctest.Wait()
		if st := restarted.Stats(); st.Draining != 0 || st.Idle != 1 || api.starts.Load() != 2 || creates.Load() != 2 {
			t.Fatalf("after confirmed exit: stats=%+v starts=%d creates=%d", st, api.starts.Load(), creates.Load())
		}
	})
}
