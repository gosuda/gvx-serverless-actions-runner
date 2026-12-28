package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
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
		first.kopts.RegistrationURL = "https://github.com/o/r"
		controller := start(first, nil)
		before := time.Now()
		controller.Shutdown(context.Background())
		first.Close()
		if time.Since(before) != 75*time.Second || deletes.Load() != 1 || api.removals.Load() != 1 {
			t.Fatalf("shutdown took %v, deletes=%d removals=%d", time.Since(before), deletes.Load(), api.removals.Load())
		}

		second := testKube(t, transport)
		second.kopts.RegistrationURL = "https://github.com/o/r/"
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

func TestPreviousOwnerCompatibility(t *testing.T) {
	raw := func(repo, group, set string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(repo+"\x00"+group+"\x00"+set)))
	}
	const repo = "https://github.com/o/r"
	var listing []podInfo
	l := testKube(t, func(r *http.Request) *http.Response {
		b, _ := json.Marshal(map[string]any{"items": listing})
		return kubeReply(200, string(b))
	})
	l.kopts.RegistrationURL = repo
	l.kopts.RunnerGroup = "team"
	for i, owner := range []string{
		raw(repo+"/", "team", "gvx"),
		raw(repo, "team", "gvx"),
		raw(repo+"2", "team", "gvx"),
		raw(repo, "other", "gvx"),
		raw(repo, "team", "other"),
	} {
		name := fmt.Sprintf("pod-%d", i)
		listing = append(listing, podInfo{Metadata: objectMeta{Namespace: "ns", Name: name, UID: name, Labels: l.labels(name), Annotations: map[string]string{annotationOwner: owner}}})
	}
	pods, err := l.recoverPods(t.Context())
	if err != nil || len(pods) != 2 || pods[0].name != "pod-0" || pods[1].name != "pod-1" {
		t.Fatalf("recovered %v, err=%v", pods, err)
	}
}

func TestRecoverLargeInventory(t *testing.T) {
	var pods []podInfo
	l := testKube(t, func(r *http.Request) *http.Response {
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("continue"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit < 1 || offset >= len(pods) {
			t.Fatalf("invalid pagination %v", q)
		}
		end := min(offset+limit, len(pods))
		next := ""
		if end < len(pods) {
			next = strconv.Itoa(end)
		}
		body, _ := json.Marshal(map[string]any{"metadata": map[string]string{"continue": next}, "items": pods[offset:end]})
		return kubeReply(200, string(body))
	})
	padding := strings.Repeat("x", 42<<10)
	for i := range 100 {
		name := fmt.Sprintf("pod-%d", i)
		pods = append(pods, podInfo{Metadata: objectMeta{
			Name: name, UID: name, Namespace: "ns", Labels: l.labels(name), Annotations: map[string]string{annotationOwner: l.owner(), "padding": padding},
		}})
	}
	handles, err := l.recoverPods(t.Context())
	if err != nil || len(handles) != len(pods) {
		t.Fatalf("recovered %d of %d, err=%v", len(handles), len(pods), err)
	}
	for i, h := range handles {
		if h.name != pods[i].Metadata.Name {
			t.Fatalf("wrong Pod at index %d: %q", i, h.name)
		}
	}
}

func TestUncertainCreateNeedsConfirmedAbsence(t *testing.T) {
	for _, outcome := range []string{"delayed", "never created", "foreign attempt"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var pod podInfo
				var deleted atomic.Int32
				var gone atomic.Bool
				api := &recoveryAPI{}
				l := testKube(t, func(r *http.Request) *http.Response {
					switch {
					case strings.HasSuffix(r.URL.Path, "/replacement"):
						if r.Method == http.MethodDelete {
							return kubeReply(404, "")
						}
						return kubeReply(200, `{"metadata":{"uid":"new-uid"}}`)
					case strings.Contains(r.URL.Path, "/secrets"):
						return kubeReply(200, `{"metadata":{"uid":"secret"}}`)
					case r.Method == http.MethodPost:
						if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
							t.Error(err)
						}
						pod.Metadata.UID = "delayed-uid"
						if outcome == "foreign attempt" {
							pod.Metadata.Annotations[annotationAttempt] = "different"
						}
						return kubeReply(504, "")
					case r.Method == http.MethodGet:
						if time.Since(start) < 500*time.Millisecond || gone.Load() || outcome == "never created" {
							return kubeReply(404, "")
						}
						body, _ := json.Marshal(pod)
						return kubeReply(200, string(body))
					default:
						deleted.Add(1)
						return kubeReply(202, "")
					}
				})
				s := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: api, Start: func(ctx context.Context, name, jit string) (scaler.Sandbox, error) {
					if api.starts.Load() > 1 {
						return l.trackPod(l.ctx, "replacement", "new-uid"), nil
					}
					return l.Start(ctx, name, jit)
				}})
				defer s.Shutdown(context.Background())
				msg := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}
				if err := s.Scale(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
				time.Sleep(500 * time.Millisecond)
				synctest.Wait()
				if api.starts.Load() != 1 || s.Stats().Draining != 1 {
					t.Fatalf("released slot after first 404: starts=%d stats=%+v", api.starts.Load(), s.Stats())
				}
				if outcome == "never created" {
					time.Sleep(time.Minute - time.Second)
					synctest.Wait()
					if api.starts.Load() != 1 {
						t.Fatal("released an uncertain slot before the observation window ended")
					}
				}
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if outcome == "delayed" {
					if api.starts.Load() != 1 || deleted.Load() != 1 {
						t.Fatalf("pending Pod: starts=%d deletes=%d", api.starts.Load(), deleted.Load())
					}
					gone.Store(true)
					time.Sleep(pollInterval)
					synctest.Wait()
				} else if deleted.Load() != 0 {
					t.Fatal("deleted a missing or foreign Pod")
				}
				if api.starts.Load() != 2 {
					t.Fatalf("JIT calls %d, want one replacement", api.starts.Load())
				}
			})
		})
	}
}
