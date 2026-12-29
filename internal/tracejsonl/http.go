package tracejsonl

import "github.com/johan-st/phos"

const (
	HTTPPath      = "/v1/phos/spans"
	ContentType   = "application/x-ndjson"
	MaxBatchBytes = 4 << 20
	MaxBatchSpans = 25000
)

// TraceLimit describes a rolled-back native HTTP request. A sender can
// remove the rejected pairs and retry without discarding unrelated spans.
type TraceLimit struct {
	Message     string   `json:"message"`
	TraceID     string   `json:"trace_id"`
	RejectedIDs []string `json:"rejected_ids"`
}

// ValidSpan checks a completed snapshot at the HTTP boundary. File imports
// can also contain unfinished spans and older records without a trace ID.
func ValidSpan(s phos.Snapshot) bool {
	return s.ID != "" && s.TraceID != "" && s.ID != s.ParentID &&
		s.Kind >= phos.Internal && s.Kind <= phos.Consumer &&
		!s.TimeStart.IsZero() && !s.TimeEnd.IsZero() && !s.TimeEnd.Before(s.TimeStart)
}
