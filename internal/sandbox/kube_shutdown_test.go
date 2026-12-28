package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

// A canceled Pod POST used to run a synchronous ten-second Secret DELETE
// inside Start. This delayed deregistration past the shared shutdown deadline.
func TestPartialPodCreateUsesRemainingShutdownBudget(t *testing.T) {
	for _, remaining := range []time.Duration{time.Second, 25 * time.Millisecond} {
		t.Run(remaining.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				time.Sleep(time.Second - remaining)

				creating := make(chan struct{})
				var deletes atomic.Int32
				l := testKube(t, func(r *http.Request) *http.Response {
					switch {
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/secrets"):
						return kubeReply(201, `{"metadata":{"uid":"s1"}}`)
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pods"):
						close(creating)
						<-r.Context().Done()
						return kubeReply(504, "")
					case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/secrets/"):
						deletes.Add(1)
						<-r.Context().Done()
						return kubeReply(503, "")
					case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pods/"):
						return kubeReply(404, "")
					default:
						t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
						return kubeReply(400, "")
					}
				})
				api := &recoveryAPI{}
				s := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: api,
					Start: func(ctx context.Context, name, jit string) (scaler.Sandbox, error) { return l.Start(ctx, name, jit) },
				})
				done := make(chan error, 1)
				go func() {
					done <- s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}})
				}()
				<-creating
				start := time.Now()
				s.Shutdown(ctx)
				l.Close()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if elapsed := time.Since(start); elapsed != remaining || api.removals.Load() != 1 || deletes.Load() != 1 {
					t.Errorf("shutdown took %s with %s left, deregistrations=%d, Secret deletes=%d", elapsed, remaining, api.removals.Load(), deletes.Load())
				}
				if s.Stats().Draining != 1 {
					t.Error("shutdown reported an unconfirmed exit")
				}
			})
		})
	}
}

// Exercise the real SDK backoff on a synchronous transport. No requests leave
// the test. A slow 204 can consume just as much of the budget as a 503.
func startupSDK(t *testing.T, remove kubeTransport) *scaleset.Client {
	t.Helper()
	transport := kubeTransport(func(r *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(r.URL.Path, "/registration-token"):
			return kubeReply(201, `{"token":"test"}`)
		case strings.HasSuffix(r.URL.Path, "/runner-registration"):
			encode := base64.RawURLEncoding.EncodeToString
			header := encode([]byte(`{"alg":"none"}`))
			expiry := encode([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())))
			return kubeReply(200, fmt.Sprintf(`{"url":"https://actions.test","token":"%s.%s."}`, header, expiry))
		case strings.HasSuffix(r.URL.Path, "/generatejitconfig"):
			return kubeReply(200, `{"runner":{"id":1,"name":"runner"}}`)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/agents/1"):
			return remove(r)
		default:
			t.Errorf("unexpected SDK request %s %s", r.Method, r.URL.Path)
			return kubeReply(400, "")
		}
	})
	api, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: "https://github.com/o/r", PersonalAccessToken: "test",
	}, scaleset.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	return api
}

func TestSecretCleanupDuringDeregistration(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		seconds                          int
		backoff, duringPatch, failDelete bool
		latency                          time.Duration
	}{
		{"immediate", 0, false, true, false, 2 * time.Second},
		{"late Secret", 0, false, true, false, 2 * time.Second},
		{"slow response", 2, false, true, false, 2 * time.Second},
		{"late response", 74, false, true, false, 2 * time.Second},
		{"retry with room", 67, true, false, false, 2 * time.Second},
		{"late confirmation", 74, true, false, false, 100 * time.Millisecond},
		{"late retry", 74, true, false, false, 2 * time.Second},
		{"both unavailable", 74, true, true, true, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				var removed, deleted atomic.Bool
				delay := time.Duration(tc.seconds) * time.Second
				api := startupSDK(t, func(r *http.Request) *http.Response {
					if calls.Add(1) == 1 && tc.backoff {
						resp := kubeReply(503, "")
						resp.Header = http.Header{"Retry-After": []string{fmt.Sprint(tc.seconds)}}
						return resp
					}
					if !tc.backoff {
						time.Sleep(delay)
					}
					removed.Store(true)
					return kubeReply(204, "")
				})
				a := &startupAPI{t: t, phase: "Running"}
				creating := make(chan struct{})
				var firstDelete time.Time
				transport := func(r *http.Request) *http.Response {
					switch {
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pods") && !tc.duringPatch:
						close(creating)
						<-r.Context().Done() // the Pod committed just as shutdown began
					case r.Method == http.MethodPatch:
						close(creating)
						<-r.Context().Done()
						return kubeReply(503, "")
					case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/pods/"):
						if !removed.Load() {
							t.Error("stopped a Pod before deregistration")
						}
						a.checkDelete(r, "p1")
						deleted.Store(true)
						return kubeReply(404, "")
					case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/secrets/"):
						if firstDelete.IsZero() {
							firstDelete = time.Now()
							if tc.failDelete {
								return kubeReply(503, "")
							}
						}
						if tc.name == "late Secret" {
							// Accepted while terminating, then confirmed absent at 74s.
							a.keepSecret = time.Since(firstDelete) < 71*time.Second
							if a.secretDeletes > 0 {
								return a.respond(r)
							}
						}
						if !a.secretGone {
							select {
							case <-r.Context().Done():
								return kubeReply(503, "")
							case <-time.After(tc.latency):
							}
						}
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
						return kubeReply(200, `{"items":[]}`)
					}
					return a.respond(r)
				}
				l := testKube(t, transport)
				s := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: api,
					Start: func(ctx context.Context, _, jit string) (scaler.Sandbox, error) { return l.Start(ctx, "runner", jit) },
				})
				done := make(chan error, 1)
				go func() {
					done <- s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}})
				}()
				select {
				case <-creating:
				case err := <-done:
					t.Fatalf("start did not reach shutdown boundary: %v", err)
				}
				start := time.Now()
				s.Shutdown(context.Background())
				l.Close()
				elapsed := time.Since(start)
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if tc.name == "late Secret" && elapsed != 74*time.Second {
					t.Errorf("missed the last second of the shutdown budget: elapsed %s", elapsed)
				}
				if !removed.Load() || !deleted.Load() || elapsed < delay || elapsed > scaler.ShutdownTimeout {
					t.Errorf("deregistration or Pod cleanup failed after %v", elapsed)
				}
				if _, err := testKube(t, transport).Recover(t.Context()); err != nil {
					t.Fatal(err)
				}
				advanceStartup(2 * time.Minute)
				if !a.secretGone || a.secretDeletes < 2 || !firstDelete.Equal(start) || s.Stats().Draining != 0 {
					t.Errorf("shutdown %s, first Secret DELETE at %s, removed=%t, confirmed=%t", elapsed, firstDelete.Sub(start), a.secretGone, a.secretDeletes >= 2)
				}
			})
		})
	}
}

type busyStartupAPI struct{ recoveryAPI }

func (a *busyStartupAPI) RemoveRunner(context.Context, int64) error {
	a.removals.Add(1)
	return scaleset.JobStillRunningError
}

func TestRestartAfterFailedSecretOwnerAndBusyRunner(t *testing.T) {
	for _, tc := range []struct {
		phase, beforeShutdown string
	}{
		{"Running", "busy"}, {"Succeeded", "busy"}, {"Failed", "busy"},
		{"Succeeded", "natural exit"}, {"Failed", "natural exit"}, {"Running", "stop"},
	} {
		t.Run(tc.phase+"/"+tc.beforeShutdown, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, phase: "Running", patchFailures: 3, keepSecret: true, secretDeleteFailures: 100}
				var pod podInfo
				var podDeleted atomic.Bool
				transport := func(r *http.Request) *http.Response {
					switch {
					case strings.HasSuffix(r.URL.Path, "/replacement"):
						if r.Method == http.MethodDelete {
							return kubeReply(404, "")
						}
						return kubeReply(200, runningPod)
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pods"):
						if json.NewDecoder(r.Body).Decode(&pod) != nil {
							t.Error("could not decode Pod")
						}
						pod.Metadata.Namespace = "ns"
						pod.Metadata.UID = "p1"
						pod.Status.Phase = "Running"
						a.attempt = pod.Metadata.Annotations[annotationAttempt]
						a.secretOwner = pod.Metadata.Annotations[annotationOwner]
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods/runner") && podDeleted.Load():
						return kubeReply(404, "")
					case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/pods/runner"):
						podDeleted.Store(true)
						return a.respond(r)
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
						if podDeleted.Load() {
							return kubeReply(200, `{"items":[]}`)
						}
						b, _ := json.Marshal(map[string]any{"items": []podInfo{pod}})
						return kubeReply(200, string(b))
					}
					return a.respond(r)
				}
				first := testKube(t, transport)
				api := &busyStartupAPI{}
				var runnerAPI scaler.RunnerAPI = api
				if tc.beforeShutdown == "stop" {
					runnerAPI = &api.recoveryAPI
				}
				old := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: runnerAPI,
					Start: func(ctx context.Context, _, jit string) (scaler.Sandbox, error) {
						return first.Start(ctx, "runner", jit)
					},
				})
				msg := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}
				if err := old.Scale(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
				advanceStartup(pollInterval)
				if tc.beforeShutdown == "natural exit" {
					a.mu.Lock()
					a.phase = tc.phase
					a.mu.Unlock()
				}
				advanceStartup(time.Minute)
				start := time.Now()
				old.Shutdown(t.Context())
				first.Close()
				if tc.beforeShutdown == "stop" && time.Since(start) != scaler.ShutdownTimeout {
					t.Error("did not use the common shutdown deadline during the Secret outage")
				}
				if time.Since(start) > scaler.ShutdownTimeout || old.Stats().Draining != 1 || api.starts.Load() != 1 {
					t.Error("failed Secret cleanup exceeded shutdown budget or released the slot")
				}
				if api.removals.Load() == 0 || a.patches != 3 || a.secretGone || a.secretDeletes == 0 {
					t.Fatal("expected unconfirmed Secret deletion")
				}
				if podDeleted.Load() {
					t.Error("controller discarded the only surviving Secret identity")
				}
				a.secretDeleteFailures = 0
				previous := a.secretDeletes
				if pod.Metadata.Annotations[annotationSecretUID] != "s1" {
					t.Error("missing Secret UID on Pod")
				}
				pod.Status.Phase = tc.phase
				a.phase = tc.phase
				second := testKube(t, transport)
				handles, err := second.Recover(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				var existing []scaler.Sandbox
				for _, h := range handles {
					existing = append(existing, h)
				}
				restarted := &recoveryAPI{}
				current := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: restarted, Existing: existing,
					Start: func(ctx context.Context, _, _ string) (scaler.Sandbox, error) {
						return second.trackPod(second.ctx, "replacement", "pod-1"), nil
					},
				})
				defer current.Shutdown(t.Context())
				if err := current.Scale(t.Context(), msg); err != nil {
					t.Fatal(err)
				}
				advanceStartup(time.Minute)
				a.mu.Lock()
				if a.podDeletes != 0 || restarted.starts.Load() != 0 {
					t.Error("released the slot before recovered Secret cleanup")
				}
				a.phase = "Succeeded"
				a.mu.Unlock()
				advanceStartup(2 * pollInterval)
				a.mu.Lock()
				if a.secretDeletes <= previous || restarted.starts.Load() != 0 {
					t.Error("did not retain the slot during recovered Secret cleanup")
				}
				a.keepSecret = false
				a.mu.Unlock()
				advanceStartup(time.Minute)
				if !a.secretGone || a.podDeletes != 1 || restarted.starts.Load() != 1 {
					t.Error("recovery lost the unowned Secret or the runner slot")
				}
			})
		})
	}
}

func TestRestartOnlyReclaimsMatchingSecret(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		wantSecretDelete, wantPodDelete bool
	}{
		{"matching", true, true},
		{"lost Secret UID annotation", true, true},
		{"interrupted recovery", true, true},
		{"different owner", false, true},
		{"different attempt", false, true},
		{"recreated with copied annotations", false, true},
		{"no attempt", false, true},
		{"legacy", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, attempt: "our-attempt"}
				var pod podInfo
				unavailable := tc.name == "interrupted recovery"
				transport := func(r *http.Request) *http.Response {
					if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods") {
						b, _ := json.Marshal(map[string]any{"items": []podInfo{pod}})
						return kubeReply(200, string(b))
					}
					if r.Method == http.MethodPatch {
						if unavailable {
							return kubeReply(503, "")
						}
						if tc.name == "recreated with copied annotations" {
							return kubeReply(200, fmt.Sprintf(`{"metadata":{"name":"runner","uid":"s2","annotations":{%q:%q,%q:%q}}}`, annotationAttempt, a.attempt, annotationOwner, a.secretOwner))
						}
					}
					return a.respond(r)
				}
				l := testKube(t, transport)
				pod.Metadata = objectMeta{
					Name: "runner", UID: "p1", Namespace: "ns", Labels: l.labels("runner"),
					Annotations: map[string]string{annotationOwner: l.owner(), annotationAttempt: a.attempt, annotationSecretUID: "s1"},
				}
				pod.Status.Phase = "Succeeded"
				a.secretOwner = l.owner()
				switch tc.name {
				case "different owner":
					a.secretOwner = "different"
				case "different attempt":
					a.attempt = "different"
				case "legacy":
					delete(pod.Metadata.Annotations, annotationOwner)
				case "no attempt":
					delete(pod.Metadata.Annotations, annotationAttempt)
				case "lost Secret UID annotation":
					delete(pod.Metadata.Annotations, annotationSecretUID)
				}
				if unavailable {
					handles, err := l.Recover(t.Context())
					if err != nil || len(handles) != 1 {
						t.Fatal("lost terminal Pod identity")
					}
					advanceStartup(time.Minute)
					l.Close()
					checkStartupDone(t, handles[0], false)
					if a.secretDeletes != 0 || a.podDeletes != 0 {
						t.Fatal("discarded recovery evidence after an API error")
					}
					unavailable = false
					l = testKube(t, transport)
				}
				if _, err := l.Recover(t.Context()); err != nil {
					t.Fatal(err)
				}
				advanceStartup(time.Minute)
				l.Close()
				if a.secretGone != tc.wantSecretDelete || (a.secretDeletes > 0) != tc.wantSecretDelete || (a.podDeletes > 0) != tc.wantPodDelete {
					t.Errorf("unexpected recovery, Secret DELETEs=%d, Pod DELETEs=%d", a.secretDeletes, a.podDeletes)
				}
			})
		})
	}
}
