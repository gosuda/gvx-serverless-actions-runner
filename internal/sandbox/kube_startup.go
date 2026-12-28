package sandbox

import (
	"fmt"
	"log/slog"
	"time"
)

// Prefer server creation time over the response time, including when the
// first evidence of creation comes from GET or a restart inventory.
func podCreationTime(m objectMeta) time.Time {
	now := time.Now()
	if m.CreationTimestamp.IsZero() || m.CreationTimestamp.After(now) {
		return now
	}
	return m.CreationTimestamp
}

// Only the first transition to Running matters. A delayed poll or an API error
// at the deadline must never turn a running job into a startup failure.
type podStartup struct {
	created time.Time
	reason  string
}

func (s *podStartup) expired(log *slog.Logger, limit time.Duration, st podState) bool {
	if s.created.IsZero() {
		return false
	}
	elapsed := time.Since(s.created)
	switch st.phase {
	case "Running":
		log.Info("Runner Pod running", slog.Duration("elapsed", elapsed))
		s.created = time.Time{}
	case "Pending":
		if s.reason != st.reason {
			s.reason = st.reason
			log.Info("Runner Pod waiting", slog.String("reason", st.reason), slog.Duration("elapsed", elapsed))
		}
		if limit == 0 {
			limit = DefaultKubeStartupTimeout
		}
		return elapsed >= limit
	}
	return false
}

func (s *podStartup) timeoutError(log *slog.Logger) error {
	elapsed := time.Since(s.created)
	log.Warn("Runner Pod startup timed out", slog.String("reason", s.reason), slog.Duration("elapsed", elapsed))
	return fmt.Errorf("pod startup timed out after %s: %s", elapsed, s.reason)
}
