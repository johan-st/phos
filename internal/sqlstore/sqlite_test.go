package sqlstore

import (
	"errors"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
)

func TestLegacyUnknownDuration(t *testing.T) {
	var s storage.Summary
	if err := decodeSummary([]byte(`{"trace_id":"old","start_ms":1730002000000,"end_ms":0,"duration_ms":-9223372036854.775}`), &s); err != nil {
		t.Fatal(err)
	}
	if !s.UnknownDuration || s.Duration != 0 || s.TraceID != "old" {
		t.Fatal("negative duration in legacy summary", s)
	}
}

func TestNewTraceByteLimit(t *testing.T) {
	p := phos.Snapshot{TraceID: "trace", ID: "span"}
	raw, err := tracejsonl.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate earlier spans without allocating the whole 50 MiB trace.
	tr := newTrace{bytes: maxTraceBytes - len(raw)}
	if err := tr.add(p, raw); err != nil {
		t.Fatalf("at limit: %v", err)
	}
	if err := tr.add(p, raw); !errors.Is(err, storage.ErrLimit) {
		t.Fatalf("above limit: %v", err)
	}
}
