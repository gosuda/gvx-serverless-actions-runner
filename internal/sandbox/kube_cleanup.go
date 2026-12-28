package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A timed-out CREATE may still commit after the first 404. Require fresh
// evidence of absence at least a minute apart before releasing that slot.
const createObservationWindow = time.Minute

func confirmedMissing(uid string, missingSince *time.Time) bool {
	if uid != "" {
		return true
	}
	if missingSince.IsZero() {
		*missingSince = time.Now()
	}
	return time.Since(*missingSince) >= createObservationWindow
}

type objectMeta struct {
	ResourceVersion   string            `json:"resourceVersion"`
	CreationTimestamp time.Time         `json:"creationTimestamp,omitzero"`
	Name              string            `json:"name"`
	UID               string            `json:"uid"`
	Namespace         string            `json:"namespace"`
	Labels            map[string]string `json:"labels"`
	Annotations       map[string]string `json:"annotations"`
	DeletionTimestamp *string           `json:"deletionTimestamp"`
}

type podInfo struct {
	Metadata objectMeta `json:"metadata"`
	Status   struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

type kubeHandle struct {
	name, uid       string
	created         time.Time
	attempt         string        // only needed when the create response was lost
	secretReady     chan struct{} // closed only after linking or confirming removal
	recoveredSecret *jitSecret
	readOnly        bool
	done, stop      chan struct{}
	once            sync.Once
	startErr        error // set by Start before returning a partial handle
	err             error // owned by the Pod watcher
}

func (h *kubeHandle) Done() <-chan struct{} { return h.done }
func (h *kubeHandle) Err() error {
	if h.startErr != nil {
		return h.startErr
	}
	return h.err
}

// Stop asks the sole watcher to delete the Pod. Done reports actual exit.
func (h *kubeHandle) Stop() { h.once.Do(func() { close(h.stop) }) }

func (l *KubeLauncher) trackPod(ctx context.Context, name, uid string) *kubeHandle {
	return l.observe(ctx, &kubeHandle{name: name, uid: uid, created: time.Now()})
}

func (l *KubeLauncher) observe(ctx context.Context, h *kubeHandle) *kubeHandle {
	h.done = make(chan struct{})
	h.stop = make(chan struct{})
	l.wg.Go(func() { l.watch(ctx, h) })
	return h
}

// watch never treats canceling a watch or accepting a DELETE as proof of exit.
func (l *KubeLauncher) watch(ctx context.Context, h *kubeHandle) {
	stop := h.stop
	startup := podStartup{created: h.created}
	var requested, deleting bool
	var missingSince time.Time
	var rejectedVersion string
	var waitSecret <-chan struct{}
	log := l.logger.With(slog.String("pod", h.name))
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			stop = nil
			requested = true
		case <-waitSecret:
			// Recheck immediately even if less than one poll interval remains.
			waitSecret = nil
		case <-time.After(pollInterval):
		}
		st, err := l.api.podStatus(ctx, l.kopts.Namespace, h.name)
		switch {
		case errors.Is(err, errNotFound):
			if !confirmedMissing(h.uid, &missingSince) {
				continue
			}
			l.finishPod(ctx, h, false)
			return
		case err != nil:
			log.Debug("Read Pod status failed", slog.Any("error", err))
			continue
		case st.metadata.UID == "":
			log.Warn("Cannot identify runner Pod")
			continue
		case h.uid == "":
			if h.attempt == "" || st.metadata.Annotations[annotationAttempt] != h.attempt || st.metadata.Annotations[annotationOwner] != l.owner() {
				// A same-name Pod can disappear before our CREATE commits.
				if !confirmedMissing(h.uid, &missingSince) {
					continue
				}
				h.err = errors.New("Pod belongs to a different create attempt")
				l.finishPod(ctx, h, false)
				return
			}
			h.uid = st.metadata.UID
			startup.created = podCreationTime(st.metadata)
		case st.metadata.UID != h.uid:
			if h.err == nil {
				h.err = errors.New("Pod was replaced")
			}
			l.finishPod(ctx, h, false)
			return
		}
		deleting = deleting || st.metadata.DeletionTimestamp != nil
		if st.phase == "Succeeded" || st.phase == "Failed" {
			if st.phase == "Failed" && !h.readOnly && h.err == nil {
				h.err = fmt.Errorf("pod failed: %s", st.reason)
			}
			l.finishPod(ctx, h, !deleting && !h.readOnly)
			return
		}
		if deleting || h.readOnly {
			continue
		}
		version := ""
		if !requested {
			if !startup.expired(log, l.kopts.StartupTimeout, st) {
				continue
			}
			// A kubelet can publish Running after the GET. Never retry this
			// conditional stop as an unconditional Stop on a stale observation.
			version = st.metadata.ResourceVersion
			if version == "" {
				log.Warn("Cannot verify pending Pod resourceVersion")
				continue
			}
			if version == rejectedVersion {
				continue
			}
		}
		// Keep polling while cleanup is blocked. A Pending Pod can start,
		// disappear or be replaced while we wait for the Secret.
		if ready := l.preparePodCleanup(h); ready != nil {
			select {
			case <-ready:
				waitSecret = nil
			default:
				waitSecret = ready
				continue
			}
		}
		gone, err := l.api.deletePod(ctx, l.kopts.Namespace, h.name, h.uid, version, int64(l.opts.StopTimeout/time.Second))
		if err != nil {
			log.Warn("Delete runner Pod failed", slog.Any("error", err))
			// A conflict requires a fresh poll. Other permanent API rejections
			// should not be repeated against an unchanged Pending Pod.
			retry := retryable(err)
			if status, ok := errors.AsType[*kubeError](err); ok && !retry && status.code != http.StatusConflict {
				rejectedVersion = version
			}
			requested = requested && retry
			continue
		}
		if version != "" {
			h.err = startup.timeoutError(log)
		}
		if gone {
			l.finishPod(ctx, h, false)
			return
		}
		deleting = true
	}
}

// The watcher starts recovered Secret cleanup only when the Pod has exited
// or is eligible for deletion. New attempts already have a pending owner PATCH
// or rollback, and must observe the result of that same operation.
func (l *KubeLauncher) preparePodCleanup(h *kubeHandle) <-chan struct{} {
	if h.recoveredSecret != nil && h.secretReady == nil {
		h.secretReady = make(chan struct{})
		l.removeSecret(*h.recoveredSecret, h.secretReady)
	}
	return h.secretReady
}

func (l *KubeLauncher) finishPod(ctx context.Context, h *kubeHandle, deleteFinished bool) {
	if ready := l.preparePodCleanup(h); ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
	}
	close(h.done)
	if deleteFinished {
		l.deleteFinished(ctx, h.name, h.uid)
	}
}

func (l *KubeLauncher) deleteFinished(ctx context.Context, name, uid string) {
	for {
		_, err := l.api.deletePod(ctx, l.kopts.Namespace, name, uid, "", 0)
		if err == nil || ctx.Err() != nil {
			return
		}
		l.logger.Warn("Delete finished Pod failed", slog.String("pod", name), slog.Any("error", err))
		if !retryable(err) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func deleteOptions(uid, version string) map[string]any {
	preconditions := map[string]string{"uid": uid}
	if version != "" {
		preconditions["resourceVersion"] = version
	}
	return map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background", "preconditions": preconditions}
}

// deletePod retries transient errors within one poll cycle. Only a 404 means
// the Pod is already gone. A successful DELETE can leave the Pod terminating.
func (k *kubeAPI) deletePod(ctx context.Context, ns, name, uid, version string, grace int64) (gone bool, err error) {
	if uid == "" {
		return false, errors.New("cannot delete a Pod without its UID")
	}
	path := "/api/v1/namespaces/" + ns + "/pods/" + name
	options := deleteOptions(uid, version)
	options["gracePeriodSeconds"] = grace
	err = retryKube(ctx, func() error {
		_, err := k.do(ctx, http.MethodDelete, path, options)
		return err
	})
	if errors.Is(err, errNotFound) {
		return true, nil
	}
	return false, err
}

func retryKube(ctx context.Context, request func() error) error {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt != 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << (attempt - 1)):
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = request()
		if err == nil || !retryable(err) {
			break
		}
	}
	return err
}

func retryable(err error) bool {
	if status, ok := errors.AsType[*kubeError](err); ok {
		switch status.code {
		case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
		return false
	}
	n, ok := errors.AsType[net.Error](err)
	return ok && n.Timeout() || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}

// Recover returns occupied slots, including unfinished Secret cleanup for
// terminal Pods. Read every page before starting work so a failed listing can
// be retried safely.
func (l *KubeLauncher) Recover(ctx context.Context) ([]*kubeHandle, error) {
	for {
		pods, err := l.recoverPods(ctx)
		if err == nil {
			return pods, nil
		}
		l.logger.Warn("Cannot list runner Pods, suspending runner starts", slog.Any("error", err))
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (l *KubeLauncher) recoverPods(ctx context.Context) ([]*kubeHandle, error) {
	sel := labelName + "=gvx-actions-runner," + labelComponent + "=runner," + labelScaleSet + "=" + labelValue(l.kopts.ScaleSetName)
	limit := 100
	query := url.Values{"labelSelector": {sel}}
	// Earlier controllers hashed the untrimmed URL. Accept both spellings
	// while keeping the repository, runner group and full scale set name bound.
	owners := map[string]bool{
		l.owner():                           true,
		l.ownerFor(l.kopts.RegistrationURL): true,
		l.ownerFor(strings.Trim(l.kopts.RegistrationURL, "/") + "/"): true,
	}
	var pods []podInfo
	for {
		query.Set("limit", strconv.Itoa(limit))
		path := "/api/v1/namespaces/" + l.kopts.Namespace + "/pods?" + query.Encode()
		body, err := l.api.do(ctx, http.MethodGet, path, nil)
		if errors.Is(err, errResponseTooLarge) && limit > 1 {
			// Continue tokens belong to the original query. Start a new
			// snapshot with smaller pages and discard all partial results.
			limit /= 2
			query.Del("continue")
			pods = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		var page struct {
			Metadata struct {
				Continue string `json:"continue"`
			} `json:"metadata"`
			Items []podInfo `json:"items"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, err
		}
		if page.Items == nil {
			return nil, errors.New("missing Pod list items")
		}
		for _, pod := range page.Items {
			m := pod.Metadata
			labels := m.Labels
			owner := m.Annotations[annotationOwner]
			if m.Namespace != l.kopts.Namespace || labels[labelName] != "gvx-actions-runner" || labels[labelComponent] != "runner" ||
				labels[labelScaleSet] != labelValue(l.kopts.ScaleSetName) || labels[labelRunner] != m.Name ||
				owner != "" && !owners[owner] {
				continue
			}
			if m.UID == "" || m.Name == "" {
				return nil, errors.New("missing runner Pod identity")
			}
			// Do not retain potentially large annotations across pages.
			pod.Metadata.Labels = nil
			pod.Metadata.Annotations = map[string]string{
				annotationOwner: owner, annotationAttempt: m.Annotations[annotationAttempt],
				annotationSecretUID: m.Annotations[annotationSecretUID],
			}
			pods = append(pods, pod)
		}
		if page.Metadata.Continue == "" {
			break
		}
		query.Set("continue", page.Metadata.Continue)
	}
	var handles []*kubeHandle
	for _, pod := range pods {
		m := pod.Metadata
		// Legacy labels can collide. Count such Pods conservatively but never delete them.
		legacy := m.Annotations[annotationOwner] == ""
		if legacy {
			l.logger.Warn("Legacy Pod has no runner group identity. Verify ownership before manual cleanup", slog.String("pod", m.Name), slog.String("namespace", m.Namespace), slog.String("phase", pod.Status.Phase))
		}
		h := &kubeHandle{name: m.Name, uid: m.UID, readOnly: legacy}
		if attempt := m.Annotations[annotationAttempt]; !legacy && attempt != "" {
			h.recoveredSecret = &jitSecret{
				name: m.Name, uid: m.Annotations[annotationSecretUID],
				owner: m.Annotations[annotationOwner], attempt: attempt,
			}
		}
		if pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" {
			if !legacy {
				h.done = make(chan struct{})
				if h.recoveredSecret != nil {
					// The Pod exited, but its unlinked Secret may still be live.
					h.stop = make(chan struct{})
					handles = append(handles, h)
				}
				l.wg.Go(func() { l.finishPod(l.ctx, h, m.DeletionTimestamp == nil) })
			}
			continue
		}
		if pod.Status.Phase == "Pending" && !legacy {
			h.created = podCreationTime(m)
		}
		handles = append(handles, l.observe(l.ctx, h))
	}
	return handles, nil
}
