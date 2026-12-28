package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"

	"github.com/gosuda/gvx-serverless-actions-runner/internal/scaler"
)

// Count only individual requests. A synchronous transport keeps the watcher,
// rollback and scaler on the same fake clock.
type startupAPI struct {
	t   *testing.T
	mu  sync.Mutex
	log bytes.Buffer

	visibleAt                                              time.Time
	probes                                                 int
	phase, status                                          string
	runAtDelete, readFailure, replacePod                   bool
	keepSecret, replaceSecret                              bool
	loseSecretReply, otherAttempt                          bool
	secretErr, attempt, secretOwner                        string
	patchFailures, podDeleteFailures, secretDeleteFailures int

	patches, podCreates, podDeletes, secretDeletes int
	podGone, secretGone                            bool
	timeoutVersion                                 string
}

func (a *startupAPI) launcher() *KubeLauncher {
	l := testKube(a.t, a.respond)
	l.logger = slog.New(slog.NewTextHandler(&a.log, nil))
	return l
}

func (a *startupAPI) respond(r *http.Request) *http.Response {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Body != nil {
		defer r.Body.Close()
	}
	if strings.Contains(r.URL.Path, "/secrets") && !strings.Contains(r.Header.Get("Accept"), "PartialObjectMetadata") {
		a.t.Error("Secret operation must only request metadata")
	}
	const secret = `{"metadata":{"name":"runner","uid":"s1","resourceVersion":"1"}}`
	status := a.status
	if status == "" {
		status = fmt.Sprintf(`{"phase":%q,"containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}`, a.phase)
	}
	pod := fmt.Sprintf(`{"metadata":{"name":"runner","uid":"p1","resourceVersion":"2"},"status":%s}`, status)
	if a.replacePod {
		pod = strings.Replace(pod, `"uid":"p1"`, `"uid":"p2"`, 1)
	}
	switch r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/ns/") {
	case "POST secrets":
		if a.loseSecretReply {
			var s struct {
				Metadata struct{ Annotations map[string]string }
			}
			if json.NewDecoder(r.Body).Decode(&s) != nil || s.Metadata.Annotations[annotationAttempt] == "" {
				a.t.Error("missing Secret attempt")
			}
			a.attempt = s.Metadata.Annotations[annotationAttempt]
			if a.otherAttempt {
				a.attempt = "another-attempt"
			}
			return kubeReply(504, a.secretErr)
		}
		return kubeReply(201, secret)
	case "POST pods":
		a.podCreates++
		return kubeReply(201, pod)
	case "PATCH secrets/runner":
		if r.URL.Query().Get("dryRun") == "All" {
			a.probes++
			if time.Now().Before(a.visibleAt) {
				return kubeReply(404, "")
			}
			var ops []struct{ Op, Path, Value string }
			if json.NewDecoder(r.Body).Decode(&ops) != nil || len(ops) != 1 || ops[0].Op != "test" {
				a.t.Error("expected a read-only precondition")
				return kubeReply(400, "")
			}
			switch ops[0].Path {
			case "/metadata/annotations/gvx.gosuda.org~1attempt":
				if ops[0].Value == "" || ops[0].Value != a.attempt {
					return kubeReply(422, a.secretErr)
				}
			case "/metadata/name":
				if ops[0].Value != "runner" {
					a.t.Error("wrong Secret name")
				}
			default:
				a.t.Error("unexpected Secret precondition")
			}
			if a.replaceSecret {
				return kubeReply(200, `{"metadata":{"name":"runner","uid":"s2"}}`)
			}
			if a.secretGone {
				return kubeReply(404, "")
			}
			return kubeReply(200, fmt.Sprintf(`{"metadata":{"name":"runner","uid":"s1","annotations":{%q:%q,%q:%q}}}`, annotationAttempt, a.attempt, annotationOwner, a.secretOwner))
		}
		a.patches++
		a.checkPatch(r)
		if a.replaceSecret {
			return kubeReply(422, a.secretErr)
		}
		if a.patches <= a.patchFailures {
			return kubeReply(503, a.secretErr)
		}
		return kubeReply(200, secret)
	case "GET pods/runner":
		if a.readFailure {
			return kubeReply(503, "")
		}
		if a.podGone {
			return kubeReply(404, "")
		}
		return kubeReply(200, pod)
	case "DELETE pods/runner":
		a.podDeletes++
		if version := a.checkDelete(r, "p1"); version != "" {
			a.timeoutVersion = version
		}
		if a.podDeletes <= a.podDeleteFailures {
			return kubeReply(503, "")
		}
		if a.runAtDelete && a.podDeletes == 1 {
			a.phase = "Running"
			return kubeReply(409, "")
		}
		if a.podGone {
			return kubeReply(404, "")
		}
		return kubeReply(202, pod)
	case "DELETE secrets/runner":
		a.secretDeletes++
		a.checkDelete(r, "s1")
		if a.replaceSecret {
			return kubeReply(409, a.secretErr)
		}
		if a.secretDeletes <= a.secretDeleteFailures {
			return kubeReply(503, a.secretErr)
		}
		if a.secretGone {
			return kubeReply(404, "")
		}
		if a.keepSecret {
			return kubeReply(202, secret)
		}
		a.secretGone = true
		return kubeReply(200, secret)
	default:
		a.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		return kubeReply(500, "")
	}
}

func (a *startupAPI) checkPatch(r *http.Request) {
	var ops []struct {
		Op, Path string
		Value    json.RawMessage
	}
	if r.Header.Get("Content-Type") != "application/json-patch+json" || json.NewDecoder(r.Body).Decode(&ops) != nil || len(ops) != 2 {
		a.t.Error("expected a conditional JSON patch")
		return
	}
	if ops[0].Op != "test" || ops[0].Path != "/metadata/uid" || string(ops[0].Value) != `"s1"` {
		a.t.Error("owner PATCH must test the Secret UID")
	}
	var owners []struct{ Kind, Name, UID string }
	if ops[1].Op != "add" || ops[1].Path != "/metadata/ownerReferences" ||
		json.Unmarshal(ops[1].Value, &owners) != nil || len(owners) != 1 ||
		owners[0].Kind != "Pod" || owners[0].Name != "runner" || owners[0].UID != "p1" {
		a.t.Error("incorrect owner reference")
	}
}

func (a *startupAPI) checkDelete(r *http.Request, uid string) string {
	var d struct {
		Preconditions struct{ UID, ResourceVersion string }
	}
	if r.Body == nil || json.NewDecoder(r.Body).Decode(&d) != nil || d.Preconditions.UID != uid {
		a.t.Errorf("missing UID precondition on %s", r.URL.Path)
	}
	return d.Preconditions.ResourceVersion
}

func (a *startupAPI) start(limit time.Duration) *kubeHandle {
	a.t.Helper()
	l := a.launcher()
	l.kopts.StartupTimeout = limit
	h, err := l.Start(a.t.Context(), "runner", "")
	if err != nil || h == nil {
		a.t.Fatal("failed to start Pod")
	}
	return h
}

func (a *startupAPI) confirmPodDeletion() {
	a.mu.Lock()
	a.podGone = true
	a.mu.Unlock()
	advanceStartup(time.Minute)
}

func checkStartupDone(t *testing.T, h *kubeHandle, want bool) {
	t.Helper()
	select {
	case <-h.Done():
		if !want {
			t.Fatal("slot released before confirmed cleanup")
		}
	default:
		if want {
			t.Fatal("slot still held after confirmed cleanup")
		}
	}
}

func advanceStartup(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func TestPodWaitingReason(t *testing.T) {
	for name, tt := range map[string]struct{ status, want string }{
		"scheduler":              {`{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]}`, "Unschedulable"},
		"init":                   {`{"phase":"Pending","initContainerStatuses":[{"state":{"waiting":{"reason":"ErrImagePull"}}}],"containerStatuses":[{"state":{"waiting":{"reason":"PodInitializing"}}}]}`, "ErrImagePull"},
		"image":                  {`{"phase":"Pending","containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}`, "ImagePullBackOff"},
		"fallback":               {`{"phase":"Pending","reason":"SchedulingGated"}`, "SchedulingGated"},
		"failed init":            {`{"phase":"Failed","initContainerStatuses":[{"name":"cache-owner","state":{"terminated":{"reason":"Error","exitCode":13}}}]}`, "cache-owner: Error (exit 13)"},
		"exit":                   {`{"phase":"Failed","initContainerStatuses":[{"name":"cache-owner","state":{"terminated":{"reason":"Completed","exitCode":0}}}],"containerStatuses":[{"state":{"terminated":{"reason":"Error","exitCode":7}}}]}`, "Error (exit 7)"},
		"missing failure reason": {`{"phase":"Failed"}`, "Failed"},
	} {
		t.Run(name, func(t *testing.T) {
			a := &startupAPI{t: t, status: tt.status}
			st, err := a.launcher().api.podStatus(t.Context(), "ns", "runner")
			if err != nil || st.reason != tt.want {
				t.Errorf("reason = %q, %v; want %q", st.reason, err, tt.want)
			}
		})
	}
}

func TestPodStartupTimeout(t *testing.T) {
	for _, tc := range []struct {
		name            string
		limit, deadline time.Duration
		deleteFailures  int
	}{
		{"default", 0, 5 * time.Minute, 0},
		{"custom and retry", 7 * time.Second, 7 * time.Second, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, phase: "Pending", podDeleteFailures: tc.deleteFailures}
				h := a.start(tc.limit)
				advanceStartup(tc.deadline - time.Second)
				a.mu.Lock()
				if a.podDeletes != 0 {
					t.Error("deleted before timeout")
				}
				a.mu.Unlock()
				advanceStartup(time.Second + pollInterval)
				a.mu.Lock()
				if a.podDeletes == 0 || a.timeoutVersion != "2" {
					t.Error("no resourceVersion-guarded delete within one poll")
				}
				a.mu.Unlock()
				checkStartupDone(t, h, false)
				advanceStartup(30 * time.Second)
				if a.podDeletes <= tc.deleteFailures {
					t.Error("delete was not retried")
				}
				if !strings.Contains(a.log.String(), "reason=ImagePullBackOff") || !strings.Contains(a.log.String(), "elapsed=") {
					t.Error("missing startup diagnostics")
				}
				checkStartupDone(t, h, false)
				a.confirmPodDeletion()
				checkStartupDone(t, h, true)
				if h.Err() == nil || !strings.Contains(h.Err().Error(), "ImagePullBackOff") {
					t.Error("missing wait reason in timeout error")
				}
			})
		})
	}
}

func TestPodStartupDeadlineRace(t *testing.T) {
	for _, when := range []string{"4m59s", "conflict", "unavailable", "replacement"} {
		t.Run(when, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, phase: "Pending"}
				h := a.start(0)
				advanceStartup(5*time.Minute - time.Second)
				a.mu.Lock()
				switch when {
				case "4m59s":
					a.phase = "Running"
				case "conflict":
					a.runAtDelete = true
				case "unavailable":
					a.readFailure = true
				case "replacement":
					a.replacePod = true
				}
				a.mu.Unlock()
				advanceStartup(time.Second + pollInterval)
				if when == "unavailable" {
					a.mu.Lock()
					a.readFailure = false
					a.phase = "Running"
					a.mu.Unlock()
				}
				advanceStartup(10 * time.Minute)
				if when == "conflict" {
					if a.podDeletes != 1 || a.timeoutVersion != "2" {
						t.Error("unguarded delete or retry after Running")
					}
				} else if a.podDeletes != 0 {
					t.Error("deleted a running or replacement Pod")
				}
				checkStartupDone(t, h, when == "replacement")
				if when != "replacement" {
					if strings.Count(a.log.String(), "Runner Pod running") != 1 {
						t.Error("want one startup measurement")
					}
					a.confirmPodDeletion()
				}
			})
		})
	}
}

func TestSecretOwnerRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &startupAPI{t: t, phase: "Running", patchFailures: 1}
		h := a.start(0)
		advanceStartup(time.Minute)
		// Once Running, a later status change must not rearm the startup timeout.
		a.mu.Lock()
		a.phase = "Pending"
		a.mu.Unlock()
		advanceStartup(6 * time.Minute)
		if a.patches != 2 || a.podDeletes != 0 || a.secretDeletes != 0 {
			t.Errorf("PATCH=%d, deletes=%d/%d", a.patches, a.podDeletes, a.secretDeletes)
		}
		checkStartupDone(t, h, false)
		a.confirmPodDeletion()
	})
}

func TestSecretRollbackWaitsForConfirmation(t *testing.T) {
	for _, replace := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			a := &startupAPI{t: t, phase: "Pending", patchFailures: 100, keepSecret: true, replaceSecret: replace}
			h, err := a.launcher().Start(t.Context(), "runner", "")
			if h == nil || err == nil {
				t.Fatal("expected a tracked startup failure")
			}
			h.Stop()
			a.confirmPodDeletion()
			if replace {
				if a.secretGone {
					t.Error("replacement Secret was deleted")
				}
			} else {
				if a.secretDeletes == 0 {
					t.Error("no Secret cleanup request")
				}
				checkStartupDone(t, h, false)
				a.mu.Lock()
				a.secretGone = true
				a.mu.Unlock()
				advanceStartup(time.Minute)
			}
			checkStartupDone(t, h, true)
		})
	}
}

func TestSecretOwnerFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := &startupAPI{t: t, phase: "Pending", patchFailures: 100, secretDeleteFailures: 1, secretErr: rand.Text()}
		h, err := a.launcher().Start(ctx, "runner", a.secretErr)
		if h == nil || err == nil {
			t.Fatal("persistent PATCH failure must return handle and error")
		}
		if a.patches < 2 {
			t.Error("owner PATCH not retried")
		}
		cancel()
		h.Stop()
		advanceStartup(time.Minute)
		if a.podDeletes == 0 || !a.secretGone {
			t.Errorf("per-object deletes: pods=%d secrets=%d", a.podDeletes, a.secretDeletes)
		}
		checkStartupDone(t, h, false)
		a.confirmPodDeletion()
		checkStartupDone(t, h, true)
		if h.Err() == nil || strings.Contains(h.Err().Error(), a.secretErr) || strings.Contains(err.Error(), a.secretErr) || strings.Contains(a.log.String(), a.secretErr) {
			t.Error("missing failure or leaked JIT in API errors")
		}
	})
}

func TestSecretDeleteCanConfirmWithoutGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &startupAPI{t: t, phase: "Pending", patchFailures: 100}
		h, err := a.launcher().Start(t.Context(), "runner", "")
		if h == nil || err == nil {
			t.Fatal("expected a tracked rollback")
		}
		h.Stop()
		a.confirmPodDeletion()
		if !a.secretGone || a.secretDeletes < 2 {
			t.Error("an accepted delete is not confirmation")
		}
		checkStartupDone(t, h, true)
	})
}

func TestSecretCreateReplyLost(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		visibleAfter             time.Duration
		otherAttempt, wantDelete bool
	}{
		{"immediate", 0, false, true},
		{"late", 500 * time.Millisecond, false, true},
		{"late replacement", 500 * time.Millisecond, true, false},
		{"never created", 24 * time.Hour, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, loseSecretReply: true, otherAttempt: tc.otherAttempt, visibleAt: time.Now().Add(tc.visibleAfter), secretErr: rand.Text()}
				h, err := a.launcher().Start(t.Context(), "runner", a.secretErr)
				if h == nil || err == nil {
					t.Fatal("lost create response should trigger tracked cleanup")
				}
				synctest.Wait()
				if tc.visibleAfter != 0 {
					a.mu.Lock()
					if a.probes == 0 {
						t.Error("missing initial probe")
					}
					a.mu.Unlock()
					checkStartupDone(t, h, false)
				}
				if tc.name == "never created" {
					advanceStartup(createObservationWindow - time.Second)
					checkStartupDone(t, h, false)
				}
				advanceStartup(2 * time.Minute)
				if strings.Contains(err.Error(), a.secretErr) || strings.Contains(a.log.String(), a.secretErr) {
					t.Error("leaked JIT in API errors")
				}
				if a.podCreates != 0 || a.secretGone != tc.wantDelete || (!tc.wantDelete && a.secretDeletes != 0) {
					t.Errorf("unconfirmed Secret: Pod creates=%d, Secret deletes=%d", a.podCreates, a.secretDeletes)
				}
				checkStartupDone(t, h, true)
			})
		})
	}
}

// The name can briefly belong to another creator while our POST is still
// in flight. Neither a foreign object nor the first 404 resolves that POST.
func TestSecretCreateObservesTransientReplacement(t *testing.T) {
	for _, outcome := range []string{"ours after replacement", "foreign", "unmarked", "probe denied"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				own := &startupAPI{t: t, loseSecretReply: true, visibleAt: start.Add(5 * time.Second)}
				foreign := &startupAPI{t: t, attempt: "another-attempt", replaceSecret: outcome == "unmarked"}
				l := testKube(t, func(r *http.Request) *http.Response {
					elapsed := time.Since(start)
					if elapsed >= 3*time.Second && (outcome != "ours after replacement" || elapsed < 4*time.Second) {
						if r.Method != http.MethodPatch || r.URL.Query().Get("dryRun") != "All" {
							t.Error("mutating a foreign Secret")
							return kubeReply(400, "")
						}
						if outcome == "probe denied" {
							return kubeReply(403, "")
						}
						return foreign.respond(r)
					}
					return own.respond(r)
				})
				h, err := l.Start(t.Context(), "runner", "")
				if h == nil || err == nil {
					t.Fatal("missing uncertain-create handle")
				}
				advanceStartup(3 * time.Second)
				checkStartupDone(t, h, false)
				if outcome == "ours after replacement" {
					advanceStartup(2 * pollInterval)
					checkStartupDone(t, h, true)
					if !own.secretGone {
						t.Error("missed late Secret")
					}
				} else {
					advanceStartup(createObservationWindow - 4*time.Second)
					checkStartupDone(t, h, false)
					advanceStartup(2 * time.Minute)
					checkStartupDone(t, h, outcome != "probe denied")
				}
				l.Close()
				if foreign.secretDeletes != 0 || own.podCreates != 0 {
					t.Error("foreign delete or unexpected Pod creation")
				}
			})
		})
	}
}

type delayedRemovalAPI struct {
	recoveryAPI
	unavailable bool
}

func (a *delayedRemovalAPI) RemoveRunner(context.Context, int64) error {
	if a.removals.Add(1) == 1 || a.unavailable {
		return errors.New("503 Service Unavailable")
	}
	return nil
}

func TestSecretOwnerFailureHoldsOnlySlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := &startupAPI{t: t, phase: "Pending", patchFailures: 100}
		launcher := a.launcher()
		api := &delayedRemovalAPI{}
		sc := scaler.New(ctx, scaler.Config{
			ScaleSetName: "test", MaxRunners: 1, API: api,
			Start: func(ctx context.Context, _ string, jit string) (scaler.Sandbox, error) {
				h, err := launcher.Start(ctx, "runner", jit)
				if h == nil {
					return nil, err
				}
				return h, err
			},
		})
		demand := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
		for i := range 4 {
			if err := sc.Scale(ctx, demand); err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				synctest.Wait()
				a.mu.Lock()
				if a.podDeletes != 0 || !a.secretGone || api.removals.Load() != 1 {
					t.Error("expected only the Secret removed while deregistration retries")
				}
				a.mu.Unlock()
			}
			advanceStartup(time.Minute)
		}
		if api.removals.Load() != 2 {
			t.Error("failed deregistration did not recover")
		}
		if a.podCreates != 1 || api.starts.Load() != 1 || sc.Stats().Draining != 1 {
			t.Errorf("while deletion is delayed: %d Pod creates, %d JIT requests, %d draining", a.podCreates, api.starts.Load(), sc.Stats().Draining)
		}
		if a.podDeletes == 0 || !a.secretGone {
			t.Error("both cleanup requests must start")
		}
		demand.Statistics.TotalAssignedJobs = 0
		if err := sc.Scale(ctx, demand); err != nil {
			t.Fatal(err)
		}
		a.confirmPodDeletion()
		if sc.Stats().Draining != 0 {
			t.Error("slot not returned after confirmed removal")
		}
		sc.Shutdown(ctx)
	})
}

func TestOwnerFailureWaitsForStopOrNaturalExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &startupAPI{t: t, phase: "Running", patchFailures: 100}
		h, err := a.launcher().Start(t.Context(), "runner", "")
		if err == nil || h == nil {
			t.Fatal("expected a partial start")
		}
		// The scaler may withhold Stop while the runner owns a job.
		advanceStartup(15 * time.Minute)
		if a.podDeletes != 0 || !a.secretGone {
			t.Error("expected the running job to survive Secret cleanup")
		}
		checkStartupDone(t, h, false)
		a.confirmPodDeletion()
		if !a.secretGone {
			t.Error("unowned Secret survived natural exit")
		}
		checkStartupDone(t, h, true)
	})
}

func TestRejectedCreateOnlyRollsBackCreatedObjects(t *testing.T) {
	for _, resource := range []string{"secrets", "pods"} {
		t.Run(resource, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t}
				l := testKube(t, func(r *http.Request) *http.Response {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/"+resource) {
						return kubeReply(409, "")
					}
					return a.respond(r)
				})
				h, err := l.Start(t.Context(), "runner", "")
				createdSecret := resource == "pods"
				if err == nil || (h != nil) != createdSecret {
					t.Fatal("unexpected partial start handle")
				}
				advanceStartup(time.Minute)
				if a.podDeletes != 0 || a.secretGone != createdSecret {
					t.Error("wrong objects selected for cleanup")
				}
				if h != nil {
					checkStartupDone(t, h, true)
				}
			})
		})
	}
}

func TestRecoveredPendingPodUsesOriginalAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &startupAPI{t: t, phase: "Pending"}
		var list string
		l := testKube(t, func(r *http.Request) *http.Response {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods") {
				return kubeReply(200, list)
			}
			return a.respond(r)
		})
		pod := podInfo{Metadata: objectMeta{
			Name: "runner", Namespace: "ns", UID: "p1", Labels: l.labels("runner"),
			Annotations:       map[string]string{annotationOwner: l.owner()},
			CreationTimestamp: time.Now().Add(-10 * time.Minute),
		}}
		pod.Status.Phase = "Pending"
		body, _ := json.Marshal(map[string]any{"items": []podInfo{pod}})
		list = string(body)
		handles, err := l.Recover(t.Context())
		if err != nil || len(handles) != 1 {
			t.Fatal("failed to recover pending Pod")
		}
		advanceStartup(pollInterval)
		if a.podDeletes != 1 || a.timeoutVersion != "2" {
			t.Error("restarted startup timer after recovery")
		}
		checkStartupDone(t, handles[0], false)
		a.confirmPodDeletion()
		checkStartupDone(t, handles[0], true)
	})
}

func TestStartupTimeoutRequiresVersionAndHonorsPermanentErrors(t *testing.T) {
	for _, tc := range []struct {
		name, version         string
		response, wantDeletes int
	}{
		{"unversioned", "", 403, 0},
		{"forbidden", "2", 403, 1},
		{"still pending after conflict", "2", 409, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var deletes int
				l := testKube(t, func(r *http.Request) *http.Response {
					if r.Method == http.MethodDelete {
						deletes++
						if deletes > 1 {
							return kubeReply(202, "")
						}
						return kubeReply(tc.response, "")
					}
					return kubeReply(200, fmt.Sprintf(`{"metadata":{"uid":"p1","resourceVersion":%q},"status":{"phase":"Pending"}}`, tc.version))
				})
				l.kopts.StartupTimeout = time.Second
				h := l.trackPod(l.ctx, "runner", "p1")
				advanceStartup(time.Minute)
				l.Close()
				if deletes != tc.wantDeletes {
					t.Errorf("DELETEs = %d, want %d", deletes, tc.wantDeletes)
				}
				checkStartupDone(t, h, false)
			})
		})
	}
}

func TestSecretRemovalFailureNeverReportsExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &startupAPI{t: t, phase: "Pending", patchFailures: 100, secretDeleteFailures: 100, secretErr: rand.Text()}
		l := a.launcher()
		h, err := l.Start(t.Context(), "runner", a.secretErr)
		if h == nil || err == nil {
			t.Fatal("expected a partial start")
		}
		h.Stop()
		a.confirmPodDeletion()
		l.Close()
		if a.secretDeletes < 2 || a.secretGone || strings.Contains(a.log.String(), a.secretErr) {
			t.Error("unconfirmed Secret removal was not retried safely")
		}
		checkStartupDone(t, h, false)
	})
}

// A slow or lost POST must not restart the clock when the response or the
// first verifiable GET finally arrives.
func TestPodStartupTimeOrigin(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		lost, noTimestamp, starts, conflict bool
	}{
		{name: "slow response"},
		{name: "lost response", lost: true},
		{name: "no timestamp", lost: true, noTimestamp: true},
		{name: "started before deadline", lost: true, starts: true},
		{name: "started during delete", lost: true, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				a := &startupAPI{t: t, phase: "Pending", runAtDelete: tc.conflict}
				var pod podInfo
				l := testKube(t, func(r *http.Request) *http.Response {
					if !strings.Contains(r.URL.Path, "/pods") || r.Method == http.MethodDelete {
						return a.respond(r)
					}
					if r.Method == http.MethodPost {
						if json.NewDecoder(r.Body).Decode(&pod) != nil {
							t.Error("invalid Pod")
						}
						pod.Metadata.UID = "p1"
						pod.Metadata.ResourceVersion = "2"
						if !tc.noTimestamp {
							pod.Metadata.CreationTimestamp = start
							time.Sleep(25 * time.Second)
						}
						if tc.lost {
							return kubeReply(504, "")
						}
					} else if !tc.lost {
						// Only the initial creation response provided a timestamp.
						pod.Metadata.CreationTimestamp = time.Time{}
					}
					pod.Status.Phase = "Pending"
					if tc.starts && time.Since(start) >= 5*time.Minute-time.Second || tc.conflict && a.podDeletes > 0 {
						pod.Status.Phase = "Running"
					}
					body, _ := json.Marshal(pod)
					return kubeReply(200, string(body))
				})
				l.logger = slog.New(slog.NewTextHandler(&a.log, nil))
				// No Stop authorization arrives while deregistration keeps failing.
				api := &delayedRemovalAPI{unavailable: true}
				var h *kubeHandle
				var startErr error
				s := scaler.New(t.Context(), scaler.Config{MinRunners: 1, MaxRunners: 1, API: api,
					Start: func(ctx context.Context, _, jit string) (scaler.Sandbox, error) {
						h, startErr = l.Start(ctx, "runner", jit)
						return h, startErr
					},
				})
				if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}); err != nil || h == nil || (startErr != nil) != tc.lost {
					t.Fatal("unexpected launch result")
				}
				advanceStartup(5*time.Minute - time.Second - time.Since(start))
				a.mu.Lock()
				if a.podDeletes != 0 {
					t.Error("premature timeout")
				}
				a.mu.Unlock()
				advanceStartup(time.Second + pollInterval)
				if !tc.starts && (a.podDeletes != 1 || a.timeoutVersion != "2") {
					t.Errorf("missing conditional timeout at %s", time.Since(start))
				}
				advanceStartup(10 * time.Minute)
				if tc.starts && a.podDeletes != 0 || tc.conflict && a.podDeletes != 1 {
					t.Error("interrupted a running Pod")
				}
				s.Shutdown(t.Context())
				l.Close()
				if tc.lost && (api.removals.Load() < 2 || s.Stats().Draining != 1 || api.starts.Load() != 1) {
					t.Error("failed deregistration did not retain the only slot")
				}
				if !tc.noTimestamp && !tc.conflict && !strings.Contains(a.log.String(), "elapsed=5m1s") {
					t.Error("elapsed time omitted the 25-second POST delay")
				}
				checkStartupDone(t, h, false)
			})
		})
	}
}

func TestPodStartupFailureLogsOnlyStatus(t *testing.T) {
	for _, tc := range []struct{ field, name string }{
		{"containerStatuses", "runner"},
		{"initContainerStatuses", "cache-owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				marker := rand.Text()
				a := &startupAPI{t: t, status: fmt.Sprintf(`{"phase":"Failed","message":%q,%q:[{"name":%q,"state":{"terminated":{"reason":"Error","exitCode":13,"message":%q}}}]}`, marker, tc.field, tc.name, marker)}
				var logReads int
				l := testKube(t, func(r *http.Request) *http.Response {
					if strings.HasSuffix(r.URL.Path, "/log") {
						logReads++
						return kubeReply(200, marker)
					}
					return a.respond(r)
				})
				l.logger = slog.New(slog.NewTextHandler(&a.log, nil))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s := scaler.New(ctx, scaler.Config{MinRunners: 1, MaxRunners: 1, API: &recoveryAPI{}, Logger: l.logger,
					Start: func(ctx context.Context, _, _ string) (scaler.Sandbox, error) { return l.Start(ctx, "runner", marker) },
				})
				if err := s.Scale(ctx, &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{}}); err != nil {
					t.Fatal(err)
				}
				cancel() // prevent a replacement, leave the watch active
				advanceStartup(pollInterval)
				s.Shutdown(t.Context())
				l.Close()
				if strings.Contains(a.log.String(), marker) {
					t.Error("controller log included raw Pod output")
				}
				if logReads != 0 || !strings.Contains(a.log.String(), "Error (exit 13)") {
					t.Error("expected only a termination reason and exit code")
				}
			})
		})
	}
}
