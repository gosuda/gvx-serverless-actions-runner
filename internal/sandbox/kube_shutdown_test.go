package sandbox

import (
	"context"
	"encoding/base64"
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
