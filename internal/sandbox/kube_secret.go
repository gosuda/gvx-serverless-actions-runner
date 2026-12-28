package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type jitSecret struct {
	name, uid, attempt string
	owner              string // for recovery, verify the Pod's owner and attempt on the Secret
}

func (s jitSecret) path(ns string) string {
	return "/api/v1/namespaces/" + ns + "/secrets/" + s.name
}

func secretMetadata(body []byte, name string) (objectMeta, error) {
	var obj struct {
		Metadata objectMeta `json:"metadata"`
	}
	if json.Unmarshal(body, &obj) != nil || obj.Metadata.UID == "" || (obj.Metadata.Name != "" && obj.Metadata.Name != name) {
		return objectMeta{}, errors.New("missing or invalid JIT Secret identity")
	}
	return obj.Metadata, nil
}

// Test and patch in one operation so a retry cannot adopt a same-name Secret.
func (l *KubeLauncher) setSecretOwner(ctx context.Context, secret jitSecret, podUID string) error {
	patch := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": secret.uid},
		{"op": "add", "path": "/metadata/ownerReferences", "value": []map[string]string{{
			"apiVersion": "v1", "kind": "Pod", "name": secret.name, "uid": podUID,
		}}},
	}
	return retryKube(ctx, func() error {
		_, err := l.api.requestSecret(ctx, http.MethodPatch, secret.path(l.kopts.Namespace), patch)
		return err
	})
}

// Roll back the environment-only Secret independently of deregistration.
// Stop still requires the scaler's authorization, and the watcher retains
// the Pod for recovery until the Secret is confirmed gone.
func (l *KubeLauncher) rollback(secret jitSecret, pod *kubeHandle, cause error) (*kubeHandle, error) {
	if pod == nil {
		h := &kubeHandle{name: secret.name, done: make(chan struct{}), stop: make(chan struct{}), startErr: cause}
		l.removeSecret(secret, h.done)
		return h, cause
	}
	pod.startErr = cause
	l.removeSecret(secret, pod.secretReady)
	return pod, cause
}

func (l *KubeLauncher) removeSecret(secret jitSecret, done chan<- struct{}) {
	l.wg.Go(func() {
		var firstMissing time.Time
		for {
			err := retryKube(l.ctx, func() error { return l.api.deleteSecret(l.ctx, l.kopts.Namespace, &secret) })
			delay := pollInterval
			if errors.Is(err, errNotFound) {
				// A recovered Pod proves the Secret POST had already succeeded.
				if secret.owner != "" || confirmedMissing(secret.uid, &firstMissing) {
					close(done)
					return
				}
			} else if err != nil {
				l.logger.Warn("Cannot confirm JIT Secret removal", slog.String("secret", secret.name), slog.Any("error", err))
				delay = 30 * time.Second
			}
			select {
			case <-l.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	})
}

// Use the existing patch permission for a test-only dry run. The server
// checks the precondition without persisting changes or returning Secret data.
func (k *kubeAPI) testSecret(ctx context.Context, ns, name, key, value string) (objectMeta, error) {
	path := "/api/v1/namespaces/" + ns + "/secrets/" + name + "?dryRun=All"
	body, err := k.requestSecret(ctx, http.MethodPatch, path, []map[string]string{{"op": "test", "path": key, "value": value}})
	if err != nil {
		return objectMeta{}, err
	}
	m, err := secretMetadata(body, name)
	if err == nil && m.Name != name {
		return objectMeta{}, errors.New("cannot verify JIT Secret name")
	}
	return m, err
}

// Repeat UID-guarded DELETE until 404. A successful request can leave the
// Secret terminating. A precondition failure alone does not prove replacement.
func (k *kubeAPI) deleteSecret(ctx context.Context, ns string, secret *jitSecret) error {
	if secret.uid == "" || secret.owner != "" {
		// Recover a lost create or verify an identity from the Pod inventory.
		key := "/metadata/annotations/" + strings.ReplaceAll(annotationAttempt, "/", "~1")
		m, err := k.testSecret(ctx, ns, secret.name, key, secret.attempt)
		if err != nil {
			if status, ok := errors.AsType[*kubeError](err); ok && status.code == http.StatusUnprocessableEntity {
				return k.checkReplacement(ctx, ns, *secret, err)
			}
			return err
		}
		if secret.attempt == "" || m.Annotations[annotationAttempt] != secret.attempt {
			return errors.New("cannot verify JIT Secret attempt")
		}
		if secret.owner != "" && (m.Annotations[annotationOwner] != secret.owner || secret.uid != "" && secret.uid != m.UID) {
			return errNotFound
		}
		secret.uid = m.UID
	}
	_, err := k.requestSecret(ctx, http.MethodDelete, secret.path(ns), deleteOptions(secret.uid, ""))
	if status, ok := errors.AsType[*kubeError](err); ok && status.code == http.StatusConflict {
		return k.checkReplacement(ctx, ns, *secret, err)
	}
	return err
}

// Metadata observed after a conflict may prove the original Secret gone,
// but must never supply a new UID to delete.
func (k *kubeAPI) checkReplacement(ctx context.Context, ns string, secret jitSecret, conflict error) error {
	m, err := k.testSecret(ctx, ns, secret.name, "/metadata/name", secret.name)
	if err != nil {
		return err
	}
	marker := m.Annotations[annotationAttempt]
	if secret.uid != "" && m.UID != secret.uid ||
		(secret.uid == "" || secret.owner != "") && secret.attempt != "" && marker != secret.attempt {
		return errNotFound
	}
	return conflict
}
