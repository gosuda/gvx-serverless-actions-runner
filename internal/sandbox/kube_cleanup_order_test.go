package sandbox

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The watcher can see a terminal or expired Pod even before the first owner
// PATCH returns. Only a confirmed owner or Secret removal permits deletion.
func TestPodCleanupDuringOwnerPatch(t *testing.T) {
	for _, tc := range []struct {
		phase, next string
		fail        bool
	}{
		{"Succeeded", "unchanged", false}, {"Succeeded", "unchanged", true},
		{"Pending", "unchanged", false}, {"Pending", "unchanged", true},
		{"Pending", "Running", true}, {"Pending", "replacement", true},
	} {
		t.Run(fmt.Sprintf("%s/%s/fail=%t", tc.phase, tc.next, tc.fail), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &startupAPI{t: t, phase: tc.phase, keepSecret: true}
				if tc.fail {
					a.patchFailures = 3
				}
				entered, release := make(chan struct{}), make(chan struct{})
				var once sync.Once
				l := testKube(t, func(r *http.Request) *http.Response {
					if r.Method == http.MethodPatch {
						once.Do(func() {
							close(entered)
							<-release
						})
					}
					return a.respond(r)
				})
				l.kopts.StartupTimeout = time.Second
				launched := make(chan *kubeHandle, 1)
				go func() {
					h, err := l.Start(t.Context(), "runner", "")
					if (err != nil) != tc.fail {
						t.Error("unexpected owner result")
					}
					launched <- h
				}()
				<-entered
				advanceStartup(2 * pollInterval)
				a.mu.Lock()
				if a.podDeletes != 0 || a.secretDeletes != 0 {
					t.Error("deleted before owner PATCH returned")
				}
				a.mu.Unlock()
				close(release)
				h := <-launched
				if h == nil {
					t.Fatal("lost Pod handle")
				}
				advanceStartup(2 * pollInterval)
				if tc.fail {
					checkStartupDone(t, h, false)
					a.mu.Lock()
					if a.podDeletes != 0 || a.secretDeletes == 0 {
						t.Error("removed Pod before confirming Secret deletion")
					}
					if tc.next == "replacement" {
						a.replacePod = true
					} else if tc.next != "unchanged" {
						a.phase = tc.next
					}
					a.keepSecret = false
					a.mu.Unlock()
					advanceStartup(time.Minute)
				}
				if tc.next == "unchanged" {
					if a.podDeletes != 1 || tc.phase == "Pending" && a.timeoutVersion != "2" {
						t.Error("did not resume conditional Pod cleanup")
					}
				} else if a.podDeletes != 0 {
					t.Error("deleted a running or replacement Pod")
				}
				if a.secretGone != tc.fail {
					t.Error("unexpected deletion of linked Secret or lost rollback")
				}
				checkStartupDone(t, h, tc.phase == "Succeeded" || tc.next == "replacement")
			})
		})
	}
}

func TestPendingCleanupRetainsPodUntilSecretIsGone(t *testing.T) {
	for _, origin := range []string{"lost POST", "restart"} {
		for _, next := range []string{"timeout", "stop", "running", "replaced"} {
			t.Run(origin+"/"+next, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					a := &startupAPI{t: t, phase: "Pending", keepSecret: true}
					var pod podInfo
					var verified bool
					l := testKube(t, func(r *http.Request) *http.Response {
						switch {
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pods"):
							if json.NewDecoder(r.Body).Decode(&pod) != nil {
								t.Error("invalid Pod create")
							}
							pod.Metadata.UID = "p1"
							pod.Metadata.ResourceVersion = "2"
							pod.Status.Phase = "Pending"
							return kubeReply(504, "")
						case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods"):
							b, _ := json.Marshal(map[string]any{"items": []podInfo{pod}})
							return kubeReply(200, string(b))
						case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pods/runner") && origin == "lost POST" && !verified:
							verified = true
							b, _ := json.Marshal(pod)
							return kubeReply(200, string(b))
						}
						return a.respond(r)
					})
					l.kopts.StartupTimeout = time.Second
					var h *kubeHandle
					if origin == "restart" {
						a.secretOwner = l.owner()
						a.attempt = "ours"
						pod.Metadata = objectMeta{Name: "runner", Namespace: "ns", UID: "p1", Labels: l.labels("runner"),
							Annotations: map[string]string{annotationOwner: a.secretOwner, annotationAttempt: a.attempt, annotationSecretUID: "s1"}}
						pod.Status.Phase = "Pending"
						hs, err := l.Recover(t.Context())
						if err != nil || len(hs) != 1 {
							t.Fatal("missing recovered Pod")
						}
						h = hs[0]
					} else {
						var err error
						h, err = l.Start(t.Context(), "runner", "")
						if h == nil || err == nil {
							t.Fatal("expected uncertain creation")
						}
					}
					if next == "stop" {
						h.Stop()
					}
					advanceStartup(15 * time.Second)
					a.mu.Lock()
					if a.secretDeletes == 0 || a.podDeletes != 0 {
						t.Error("Pod deletion bypassed an unconfirmed Secret")
					}
					a.keepSecret = false
					if next == "running" {
						a.phase = "Running"
					}
					if next == "replaced" {
						a.replacePod = true
					}
					a.mu.Unlock()
					checkStartupDone(t, h, false)
					advanceStartup(time.Minute)
					l.Close()
					if !a.secretGone {
						t.Error("Secret cleanup did not resume")
					}
					if next == "stop" || next == "timeout" {
						if a.podDeletes != 1 || (a.timeoutVersion != "") != (next == "timeout") {
							t.Error("wrong Pod deletion after Secret confirmation")
						}
					} else if a.podDeletes != 0 {
						t.Error("deleted a running or replaced Pod")
					}
					checkStartupDone(t, h, next == "replaced")
				})
			})
		}
	}
}
