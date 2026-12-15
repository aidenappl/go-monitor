package monitor

import (
	"context"
	"encoding/json"
	"time"
)

// Event represents a single monitoring event.
// At least one of job_id, request_id, or trace_id should be present.
type Event struct {
	Timestamp string `json:"timestamp"`
	Service   string `json:"service"`
	Env       string `json:"env,omitempty"`
	JobID     string `json:"job_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	TraceID   string `json:"trace_id,omitempty"`
	UserID    string `json:"user_id,omitempty"`
	Name      string `json:"name"`
	Level     string `json:"level"`
	Data      any    `json:"data,omitempty"`
}

// newEvent creates a new Event with required fields populated.
// IDs are taken from context or global config but not auto-generated.
func newEvent(ctx context.Context, name string, data any, level string) Event {
	cfg := globalConfig.Load()

	// Get IDs from context, fall back to global job ID only
	jobID := JobID(ctx)
	if jobID == "" && cfg != nil {
		jobID = cfg.JobID
	}

	requestID := RequestID(ctx)
	traceID := TraceID(ctx)
	userID := UserID(ctx)

	service := ""
	env := ""
	if cfg != nil {
		service = cfg.Service
		env = cfg.Env
	}

	if level == "" {
		level = "info"
	}

	return Event{
		Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
		Service:   service,
		Env:       env,
		JobID:     jobID,
		RequestID: requestID,
		TraceID:   traceID,
		UserID:    userID,
		Name:      name,
		Level:     level,
		Data:      ownData(data),
	}
}

// ownData returns data with a map[string]any replaced by a shallow copy, so
// nothing downstream writes to, or keeps, the caller's map. Without it the
// source location was written into the caller's map and the map was read again
// on the shipper goroutine: emitting one map twice, or changing it after Info
// returned, was a data race (APL-681). Nested maps and slices are not copied;
// nothing writes to them (redaction copies on write), but they are read after
// the call returns, so callers must not mutate them afterwards. Any other data
// type is passed through untouched.
func ownData(data any) any {
	m, ok := data.(map[string]any)
	if !ok || m == nil {
		return data
	}
	out := make(map[string]any, len(m)+3) // + source_file/line/func
	for k, v := range m {
		out[k] = v
	}
	return out
}

// MarshalJSON implements json.Marshaler for Event.
func (e Event) MarshalJSON() ([]byte, error) {
	type EventAlias Event
	return json.Marshal(EventAlias(e))
}

// ToJSON returns the event as a JSON byte slice.
func (e Event) ToJSON() ([]byte, error) {
	return json.Marshal(e)
}
