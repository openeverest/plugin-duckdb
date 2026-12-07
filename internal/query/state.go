package query

import (
	"context"
	"sync"
	"time"
)

const (
	defaultQueryRetention = 5 * time.Minute
	maxTrackedQueries     = 1024
)

type QueryState string

const (
	QueryStateRunning   QueryState = "running"
	QueryStateCanceling QueryState = "canceling"
	QueryStateSucceeded QueryState = "succeeded"
	QueryStateCanceled  QueryState = "canceled"
	QueryStateTimedOut  QueryState = "timed_out"
	QueryStateFailed    QueryState = "failed"
)

type QueryStatus struct {
	ID          string     `json:"id"`
	State       QueryState `json:"state"`
	SubmittedAt time.Time  `json:"submittedAt"`
	StartedAt   time.Time  `json:"startedAt"`
	FinishedAt  *time.Time `json:"finishedAt,omitempty"`
	DurationMS  int64      `json:"durationMs,omitempty"`
	Result      *Result    `json:"result,omitempty"`
	Error       *errorBody `json:"error,omitempty"`
}

type queryRecord struct {
	status QueryStatus
	cancel context.CancelCauseFunc
}

type queryRegistry struct {
	mu        sync.Mutex
	entries   map[string]queryRecord
	retention time.Duration
	limit     int
}

func newQueryRegistry() *queryRegistry {
	return &queryRegistry{
		entries:   make(map[string]queryRecord),
		retention: defaultQueryRetention,
		limit:     maxTrackedQueries,
	}
}

func (r *queryRegistry) start(
	id string,
	cancel context.CancelCauseFunc,
) bool {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	if existing, ok := r.entries[id]; ok &&
		!queryStateTerminal(existing.status.State) {
		return false
	}
	r.entries[id] = queryRecord{
		status: QueryStatus{
			ID:          id,
			State:       QueryStateRunning,
			SubmittedAt: now,
			StartedAt:   now,
		},
		cancel: cancel,
	}
	return true
}

func (r *queryRegistry) finish(
	id string,
	state QueryState,
	result *Result,
	queryErr *errorBody,
) {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	record, ok := r.entries[id]
	if !ok {
		return
	}
	record.status.State = state
	record.status.FinishedAt = &now
	record.status.DurationMS = now.Sub(record.status.StartedAt).Milliseconds()
	record.status.Result = result
	record.status.Error = queryErr
	record.cancel = nil
	r.entries[id] = record
}

func (r *queryRegistry) get(id string) (QueryStatus, bool) {
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pruneLocked(now)
	record, ok := r.entries[id]
	return record.status, ok
}

func (r *queryRegistry) cancel(id string, cause error) (QueryStatus, bool) {
	r.mu.Lock()
	record, ok := r.entries[id]
	if !ok {
		r.mu.Unlock()
		return QueryStatus{}, false
	}
	if queryStateTerminal(record.status.State) {
		r.mu.Unlock()
		return record.status, true
	}
	record.status.State = QueryStateCanceling
	r.entries[id] = record
	cancel := record.cancel
	r.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
	r.mu.Lock()
	status := r.entries[id].status
	r.mu.Unlock()
	return status, true
}

func (r *queryRegistry) pruneLocked(now time.Time) {
	oldest := ""
	var oldestFinished time.Time
	for id, record := range r.entries {
		if !queryStateTerminal(record.status.State) || record.status.FinishedAt == nil {
			continue
		}
		finished := *record.status.FinishedAt
		if now.Sub(finished) > r.retention {
			delete(r.entries, id)
			continue
		}
		if oldest == "" || finished.Before(oldestFinished) {
			oldest = id
			oldestFinished = finished
		}
	}
	for len(r.entries) > r.limit && oldest != "" {
		delete(r.entries, oldest)
		oldest = ""
		oldestFinished = time.Time{}
		for id, record := range r.entries {
			if !queryStateTerminal(record.status.State) || record.status.FinishedAt == nil {
				continue
			}
			finished := *record.status.FinishedAt
			if oldest == "" || finished.Before(oldestFinished) {
				oldest = id
				oldestFinished = finished
			}
		}
	}
}

func queryStateTerminal(state QueryState) bool {
	switch state {
	case QueryStateSucceeded, QueryStateCanceled, QueryStateTimedOut, QueryStateFailed:
		return true
	default:
		return false
	}
}
