package scaler

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

func TestShutdownDeregistersOnceRegardlessOfExitOrder(t *testing.T) {
	for _, order := range []string{"before shutdown", "during shutdown", "after stop"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				api := &fakeAPI{}
				sb := newFakeSandbox()
				var name string
				s := New(ctx, Config{MaxRunners: 1, API: api, Start: func(_ context.Context, n, _ string) (Sandbox, error) {
					name = n
					return sb, nil
				}})
				if err := s.Scale(ctx, stats(1)); err != nil {
					t.Fatal(err)
				}
				msg := stats(1)
				msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
				if err := s.Scale(ctx, msg); err != nil {
					t.Fatal(err)
				}
				cancel()
				switch order {
				case "before shutdown":
					sb.exit()
					synctest.Wait()
				case "during shutdown":
					go sb.exit()
				}
				s.Shutdown(context.Background())
				if !slices.Equal(api.removed, []int64{1}) {
					t.Fatalf("removed %v, want runner 1 exactly once", api.removed)
				}
			})
		})
	}
}

type cleanupAPI struct {
	*fakeAPI
	remove func(context.Context, int64) error
}

func (a *cleanupAPI) RemoveRunner(ctx context.Context, id int64) error { return a.remove(ctx, id) }

func TestShutdownBoundsAllCleanupAndReportsPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		h := newHarness(t, 0, 2)
		h.s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		var waiting, stopped atomic.Int32
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			if ctx.Err() != nil {
				t.Error("removal inherited canceled run context")
			}
			if id == 1 {
				waiting.Add(1)
				defer waiting.Add(-1)
				<-ctx.Done()
				return ctx.Err()
			}
			return h.api.RemoveRunner(ctx, id)
		}}
		h.s.cfg.Start = func(context.Context, string, string) (Sandbox, error) {
			return &unconfirmedSandbox{newFakeSandbox(), &stopped}, nil
		}
		h.scale(t, stats(2))
		h.s.cancel()
		start := time.Now()
		h.s.Shutdown(context.Background())
		if d := time.Since(start); d != 75*time.Second {
			t.Errorf("shutdown took %v, want 75s", d)
		}
		if waiting.Load() != 0 || stopped.Load() != 1 {
			t.Errorf("waiting=%d, stopped=%d", waiting.Load(), stopped.Load())
		}
		for _, want := range []string{"pending=2", "context deadline exceeded", "Sandbox exit unconfirmed", "Deregister runner failed", "Runner deregistered"} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("log missing %q: %s", want, &logs)
			}
		}
	})
}

type unconfirmedSandbox struct {
	*fakeSandbox
	stops *atomic.Int32
}

func (s *unconfirmedSandbox) Stop() { s.stops.Add(1) }

func TestShutdownProtectsRefusedRunner(t *testing.T) {
	h := newHarness(t, 0, 1)
	h.api.refuse[1] = true
	h.scale(t, stats(1))
	_, sb := h.live(t)
	h.s.Shutdown(t.Context())
	if sb.stopped.Load() {
		t.Fatal("stopped a runner after a busy refusal")
	}
	if len(h.api.removed) != 0 {
		t.Fatal("removed a busy runner")
	}
}

func TestConcurrentIdleRemovalAndExitDeregisterOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		gate := make(chan struct{})
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			<-gate
			return h.api.RemoveRunner(ctx, id)
		}}
		h.scale(t, stats(1))
		_, sb := h.live(t)
		h.now = h.now.Add(time.Hour)
		go h.s.Scale(t.Context(), stats(0))
		synctest.Wait()
		sb.exit()
		synctest.Wait()
		close(gate)
		synctest.Wait()
		h.s.Shutdown(t.Context())
		if !slices.Equal(h.api.removed, []int64{1}) {
			t.Errorf("removed = %v, want [1]", h.api.removed)
		}
	})
}

func TestRecoveredSlotsRefillOncePerConfirmedExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previous := []*fakeSandbox{newFakeSandbox(), newFakeSandbox(), newFakeSandbox(), newFakeSandbox()}
		cfg := Config{MaxRunners: 4, API: &fakeAPI{}, Start: func(context.Context, string, string) (Sandbox, error) {
			return newFakeSandbox(), nil
		}}
		for _, sb := range previous {
			cfg.Existing = append(cfg.Existing, sb)
		}
		s := New(t.Context(), cfg)
		defer s.Shutdown(context.Background())
		if err := s.Scale(t.Context(), stats(4)); err != nil {
			t.Fatal(err)
		}
		for i, sb := range previous {
			if st := s.Stats(); st.Started != uint64(i) || st.Draining != 4-i {
				t.Fatalf("before exit %d: %+v", i, st)
			}
			sb.exit()
			synctest.Wait()
		}
		if st := s.Stats(); st.Started != 4 || st.Idle != 4 || st.Draining != 0 {
			t.Fatalf("after all exits: %+v", st)
		}
	})
}

func TestDrainingRetriesDeregistrationBeforeStopping(t *testing.T) {
	for _, cause := range []string{"job completed", "partial start"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 1, 1)
				var calls atomic.Int32
				h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
					if id == 1 && calls.Add(1) == 1 {
						return errors.New("503 Service Unavailable")
					}
					return h.api.RemoveRunner(ctx, id)
				}}
				sb := newFakeSandbox()
				if cause == "partial start" {
					h.failFirstStart(sb)
				}
				h.scale(t, stats(0))
				if cause == "job completed" {
					name, live := h.live(t)
					sb = live
					msg := stats(0)
					msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name}}
					h.scale(t, msg)
					time.Sleep(h.s.cfg.DrainTimeout)
				}
				synctest.Wait()
				if calls.Load() != 1 || sb.stopped.Load() {
					t.Fatal("stopped without deregistering or retried without backoff")
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if got := h.s.Stats(); calls.Load() != 2 || !sb.stopped.Load() || h.api.nextID != 2 || got.Draining != 0 || got.Idle != 1 {
					t.Fatalf("calls=%d stopped=%t JIT=%d stats=%+v", calls.Load(), sb.stopped.Load(), h.api.nextID, got)
				}
				if !slices.Equal(h.api.removed, []int64{1}) {
					t.Fatalf("successful removals = %v", h.api.removed)
				}
			})
		})
	}
}

func TestRetirementBackoffAndMissingRunner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 1, 1)
		sb := &delayedSandbox{newFakeSandbox()}
		h.failFirstStart(sb)
		var calls []time.Duration
		start := time.Now()
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			if id != 1 {
				return h.api.RemoveRunner(ctx, id)
			}
			calls = append(calls, time.Since(start))
			if len(calls) < 3 {
				return errors.New("503 Service Unavailable")
			}
			return scaleset.RunnerNotFoundError
		}}
		h.scale(t, stats(0))
		time.Sleep(time.Minute)
		synctest.Wait()
		want := []time.Duration{0, time.Second, 3 * time.Second}
		if !slices.Equal(calls, want) || !sb.stopped.Load() || h.api.nextID != 1 {
			t.Fatalf("removals at %v, stopped=%t, JIT=%d", calls, sb.stopped.Load(), h.api.nextID)
		}
		sb.exit()
		synctest.Wait()
		if h.api.nextID != 2 || !slices.Equal(calls, want) {
			t.Fatalf("after exit: removals at %v, JIT=%d", calls, h.api.nextID)
		}
	})
}

func TestBusyRefusalDoesNotStopPartialSandbox(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 1, 1)
		sb := newFakeSandbox()
		h.failFirstStart(sb)
		var calls atomic.Int32
		h.s.cfg.API = &cleanupAPI{h.api, func(context.Context, int64) error {
			calls.Add(1)
			return scaleset.JobStillRunningError
		}}
		h.scale(t, stats(0))
		time.Sleep(time.Hour)
		synctest.Wait()
		if calls.Load() != 1 || sb.stopped.Load() || h.api.nextID != 1 {
			t.Fatalf("calls=%d stopped=%t JIT=%d", calls.Load(), sb.stopped.Load(), h.api.nextID)
		}
		h.s.Shutdown(t.Context())
		if sb.stopped.Load() {
			t.Fatal("shutdown overrode a busy refusal")
		}
	})
}

func TestShutdownTakesOverRetirement(t *testing.T) {
	for _, state := range []string{"backoff", "in flight"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 1, 1)
				sb := newFakeSandbox()
				h.failFirstStart(sb)
				var calls atomic.Int32
				h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
					if calls.Add(1) == 1 {
						if state == "backoff" {
							return errors.New("503 Service Unavailable")
						}
						<-ctx.Done()
						return ctx.Err()
					}
					return h.api.RemoveRunner(ctx, id)
				}}
				h.scale(t, stats(0))
				synctest.Wait()
				start := time.Now()
				h.s.Shutdown(context.Background())
				if time.Since(start) != 0 || !sb.stopped.Load() || calls.Load() != 2 || !slices.Equal(h.api.removed, []int64{1}) || h.api.nextID != 1 {
					t.Fatalf("shutdown took %v, stopped=%t calls=%d removed=%v JIT=%d", time.Since(start), sb.stopped.Load(), calls.Load(), h.api.removed, h.api.nextID)
				}
			})
		})
	}
}

// Let the real SDK exhaust its four retries before the first successful DELETE.
type unavailableDeletes struct {
	calls         []time.Time
	onFirstDelete func()
}

func (u *unavailableDeletes) client(t *testing.T) *scaleset.Client {
	t.Helper()
	client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: "https://github.com/o/r", PersonalAccessToken: "test",
	}, scaleset.WithHTTPClient(u))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func (u *unavailableDeletes) Do(r *http.Request) (*http.Response, error) {
	code, body := http.StatusOK, ""
	switch {
	case strings.HasSuffix(r.URL.Path, "/registration-token"):
		code, body = http.StatusCreated, `{"token":"test"}`
	case strings.HasSuffix(r.URL.Path, "/runner-registration"):
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
		claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, time.Now().Add(time.Hour).Unix())))
		body = fmt.Sprintf(`{"url":"https://actions.test/","token":"%s.%s."}`, header, claims)
	case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/1"):
		u.calls = append(u.calls, time.Now())
		if len(u.calls) == 1 && u.onFirstDelete != nil {
			u.onFirstDelete()
		}
		code = http.StatusNoContent
		if len(u.calls) <= 5 {
			code = http.StatusServiceUnavailable
		}
	default:
		return nil, fmt.Errorf("unexpected %s %s", r.Method, r.URL)
	}
	return &http.Response{Request: r, StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestShutdownRetriesDeregistrationAcrossExit(t *testing.T) {
	for _, order := range []string{"before shutdown", "during first DELETE", "after stop"} {
		t.Run(order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 1)
				stub := &unavailableDeletes{}
				h.s.cfg.API = &cleanupAPI{h.api, stub.client(t).RemoveRunner}
				h.scale(t, stats(1))
				name, sb := h.live(t)
				msg := stats(0)
				msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
				msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name, Result: "succeeded"}}
				h.scale(t, msg)
				if h.s.Stats().Draining != 1 {
					t.Fatal("expected one completed runner awaiting exit")
				}

				switch order {
				case "before shutdown":
					sb.exit()
					synctest.Wait()
				case "during first DELETE":
					stub.onFirstDelete = sb.exit
				}
				start := time.Now()
				finished := make(chan struct{})
				go func() {
					h.s.Shutdown(t.Context())
					close(finished)
				}()
				synctest.Wait() // the SDK is backing off after its first 503
				if order != "after stop" && h.s.Stats().Draining != 0 {
					t.Error("confirmed exit still occupies a slot during deregistration")
				}
				if sb.stopped.Load() {
					t.Error("stopped a sandbox before successful deregistration")
				}
				<-finished
				elapsed, pending := time.Since(start), h.s.cleanup.pending.Load()
				if len(stub.calls) != 6 || pending != 0 || h.s.Stats().Draining != 0 || elapsed >= ShutdownTimeout {
					t.Fatalf("elapsed=%v DELETEs=%d pending=%d stats=%+v", elapsed, len(stub.calls), pending, h.s.Stats())
				}
				if stub.calls[5].Sub(stub.calls[4]) < time.Second || sb.stopped.Load() != (order == "after stop") {
					t.Fatalf("DELETEs=%v stopped=%t", stub.calls, sb.stopped.Load())
				}
			})
		})
	}
}

func TestShutdownUnresolvedDeregistration(t *testing.T) {
	unavailable := errors.New("503 Service Unavailable")
	for _, tc := range []struct {
		name  string
		exits bool
		err   error
		calls int
		wait  time.Duration
	}{
		{"exit with busy refusal", true, scaleset.JobStillRunningError, 1, 0},
		{"exit with other 404", true, scaleset.NotFoundError, 1, 0},
		{"exit while rate limited", true, &scaleset.RateLimitError{RetryAfter: time.Hour}, 1, ShutdownTimeout},
		{"exit with persistent 503", true, unavailable, 7, ShutdownTimeout},
		{"503 then busy refusal", false, scaleset.JobStillRunningError, 2, time.Second},
		{"503 then other 404", false, scaleset.NotFoundError, 2, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 1)
				h.scale(t, stats(1))
				name, sb := h.live(t)
				msg := stats(0)
				msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name}}
				h.scale(t, msg)
				var calls int
				h.s.cfg.API = &cleanupAPI{h.api, func(context.Context, int64) error {
					calls++
					if tc.exits {
						sb.exit()
					} else if calls == 1 {
						return unavailable
					}
					return tc.err
				}}
				start := time.Now()
				h.s.Shutdown(t.Context())
				if elapsed := time.Since(start); elapsed != tc.wait || calls != tc.calls || sb.stopped.Load() {
					t.Fatalf("wait=%v calls=%d stopped=%t", elapsed, calls, sb.stopped.Load())
				}
				if pending := h.s.cleanup.pending.Load(); pending != 1 || (h.s.Stats().Draining == 0) != tc.exits {
					t.Fatalf("pending=%d stats=%+v, exited=%t", pending, h.s.Stats(), tc.exits)
				}
			})
		})
	}
}

func TestExitedRunnerRetriesAfterSDKExhaustion(t *testing.T) {
	for _, cause := range []string{"natural exit", "no handle"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &unavailableDeletes{}
				client := stub.client(t)
				h := newHarness(t, 1, 1)
				h.s.cfg.Now = time.Now
				h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
					if id == 1 {
						return client.RemoveRunner(ctx, id)
					}
					return h.api.RemoveRunner(ctx, id)
				}}
				if cause == "no handle" {
					h.failFirstStart(nil)
				}
				h.scale(t, stats(0))
				if cause == "natural exit" {
					_, sb := h.live(t)
					sb.exit()
				}
				synctest.Wait()
				if st := h.s.Stats(); st.Draining != 0 || (cause == "natural exit" && st.Idle != 1) {
					t.Fatalf("a pending deregistration occupied a sandbox slot: %+v", st)
				}
				time.Sleep(5 * time.Second) // includes the existing failed-start backoff
				synctest.Wait()
				if h.api.nextID != 2 || h.s.Stats().Idle != 1 {
					t.Fatalf("replacement stalled during deregistration: JIT=%d stats=%+v", h.api.nextID, h.s.Stats())
				}
				time.Sleep(time.Hour)
				synctest.Wait()
				if len(stub.calls) != 6 || stub.calls[5].Sub(stub.calls[4]) < time.Second {
					t.Fatalf("DELETE times = %v, want one successful retry after five 503s", stub.calls)
				}
				h.s.Shutdown(t.Context())
				if len(stub.calls) != 6 || h.s.cleanup.pending.Load() != 0 {
					t.Fatalf("after shutdown: deletes=%d pending=%d", len(stub.calls), h.s.cleanup.pending.Load())
				}
			})
		})
	}
}

func TestExitedRunnerContinuesBackoffThroughShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHarness(t, 0, 1)
		start := time.Now()
		var calls []time.Duration
		h.s.cfg.API = &cleanupAPI{h.api, func(ctx context.Context, id int64) error {
			calls = append(calls, time.Since(start))
			if len(calls) < 3 {
				return errors.New("503 Service Unavailable")
			}
			return h.api.RemoveRunner(ctx, id)
		}}
		h.scale(t, stats(1))
		_, sb := h.live(t)
		h.scale(t, stats(0))
		sb.exit()
		synctest.Wait()
		h.s.Shutdown(t.Context())
		if !slices.Equal(calls, []time.Duration{0, time.Second, 3 * time.Second}) || !slices.Equal(h.api.removed, []int64{1}) {
			t.Fatalf("DELETE calls at %v, removed %v", calls, h.api.removed)
		}
	})
}

func TestExitedRunnerReportsUnresolvedRegistration(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		wait time.Duration
	}{
		{"busy", scaleset.JobStillRunningError, 0},
		{"other 404", scaleset.NotFoundError, 0},
		{"permanent", errors.New("invalid configuration"), 0},
		{"rate limited", &scaleset.RateLimitError{RetryAfter: time.Hour}, ShutdownTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newHarness(t, 0, 1)
				var logs bytes.Buffer
				h.s.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
				var calls int
				h.s.cfg.API = &cleanupAPI{h.api, func(context.Context, int64) error {
					calls++
					return tc.err
				}}
				h.scale(t, stats(1))
				_, sb := h.live(t)
				h.scale(t, stats(0))
				sb.exit()
				time.Sleep(time.Minute)
				synctest.Wait()
				start := time.Now()
				h.s.Shutdown(t.Context())
				if elapsed := time.Since(start); elapsed != tc.wait || calls != 1 || sb.stopped.Load() {
					t.Fatalf("wait=%v calls=%d stopped=%t", elapsed, calls, sb.stopped.Load())
				}
				if !strings.Contains(logs.String(), "pending=1") || !strings.Contains(logs.String(), tc.err.Error()) {
					t.Fatalf("unresolved registration missing from logs: %s", &logs)
				}
			})
		})
	}
}

type missingRegistrationEndpoint struct {
	posts, deletes atomic.Int32
}

func (c *missingRegistrationEndpoint) Do(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/registration-token") {
		c.posts.Add(1)
	}
	if r.Method == http.MethodDelete {
		c.deletes.Add(1)
	}
	return &http.Response{Request: r, StatusCode: http.StatusNotFound, Status: "404 Not Found", Body: http.NoBody}, nil
}

func TestRegistrationToken404CannotAuthorizeStoppingBusyRunner(t *testing.T) {
	httpClient := &missingRegistrationEndpoint{}
	client, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL: "https://github.com/o/r", PersonalAccessToken: "test",
	}, scaleset.WithHTTPClient(httpClient))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, 0, 1)
	h.s.cfg.API = &cleanupAPI{h.api, client.RemoveRunner}
	h.scale(t, stats(1))
	name, sb := h.live(t)
	msg := stats(1)
	msg.JobStartedMessages = []*scaleset.JobStarted{{RunnerName: name}}
	h.scale(t, msg)
	h.s.Shutdown(t.Context())
	if httpClient.posts.Load() != 1 || httpClient.deletes.Load() != 0 || sb.stopped.Load() {
		t.Fatalf("token requests=%d runner deletes=%d stopped=%t", httpClient.posts.Load(), httpClient.deletes.Load(), sb.stopped.Load())
	}
}
