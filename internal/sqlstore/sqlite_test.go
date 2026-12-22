package sqlstore

import (
	"errors"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
)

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
