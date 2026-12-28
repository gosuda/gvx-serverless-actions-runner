package scaler

import (
	"maps"
	"time"

	"github.com/actions/scaleset"
)

const (
	jobEventTTL  = time.Hour
	maxJobEvents = 8192
)

type jobEvent struct {
	requestID int64
	kind      scaleset.MessageType
}

// jobMetrics lives on the scaler across listener reconnects. The scaler's mutex
// protects both the event history and the counters read by Stats.
type jobMetrics struct {
	started     uint64
	completed   map[string]uint64
	waitCount   uint64
	waitSeconds float64

	expires map[jobEvent]time.Time
	order   []jobEvent
}

func newJobMetrics() jobMetrics {
	return jobMetrics{
		completed: make(map[string]uint64),
		expires:   make(map[jobEvent]time.Time),
	}
}

// first records events in arrival order. Replays do not extend their lifetime.
func (m *jobMetrics) first(id int64, kind scaleset.MessageType, now time.Time) bool {
	if id == 0 {
		// Without a request ID we cannot distinguish unrelated jobs.
		return true
	}
	event := jobEvent{requestID: id, kind: kind}
	if expiry, ok := m.expires[event]; ok && now.Before(expiry) {
		return false
	}
	for len(m.order) > 0 {
		oldest := m.order[0]
		if len(m.order) < maxJobEvents && now.Before(m.expires[oldest]) {
			break
		}
		delete(m.expires, oldest)
		m.order = m.order[1:]
	}
	m.expires[event] = now.Add(jobEventTTL)
	m.order = append(m.order, event)
	return true
}

func (m *jobMetrics) recordStart(j *scaleset.JobStarted, now time.Time) {
	if !m.first(j.RunnerRequestID, scaleset.MessageTypeJobStarted, now) {
		return
	}
	m.started++
	if j.QueueTime.IsZero() || j.RunnerAssignTime.IsZero() || j.RunnerAssignTime.Before(j.QueueTime) {
		return
	}
	m.waitCount++
	m.waitSeconds += j.RunnerAssignTime.Sub(j.QueueTime).Seconds()
}

func (m *jobMetrics) recordCompletion(id int64, result string, now time.Time) {
	if m.first(id, scaleset.MessageTypeJobCompleted, now) {
		m.completed[result]++
	}
}

func (m *jobMetrics) snapshot(st *Stats) {
	st.JobsStarted = m.started
	st.JobsCompleted = maps.Clone(m.completed)
	st.JobQueueWaitCount = m.waitCount
	st.JobQueueWaitSecondsSum = m.waitSeconds
}
