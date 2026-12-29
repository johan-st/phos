package sqlite_test

import (
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/sqlite"
)

type statusCode struct{}

func (statusCode) LogValue() slog.Value { return slog.IntValue(201) }

func TestMixedTraceSummaries(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "mixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	start := time.Unix(1_730_000_000, 0).UTC()
	root := phos.Snapshot{TraceID: "existing", ID: "root", Name: "api:read", TimeStart: start, TimeEnd: start.Add(time.Minute)}
	first, err := db.Ingest(ctx, storage.Batch{Spans: []phos.Snapshot{root}})
	if err != nil {
		t.Fatal(err)
	}
	child := phos.Snapshot{TraceID: "existing", ParentID: "root", ID: "child", Name: "db:get", TimeStart: start.Add(time.Second), TimeEnd: start.Add(2 * time.Second)}
	fresh, leaf := root, child
	fresh.TraceID, leaf.TraceID = "fresh", "fresh"
	changed := fresh
	changed.Name = "api:write"
	changed.Attrs = []slog.Attr{slog.Any("http.status_code", statusCode{})}
	single := phos.Snapshot{ID: "solo", Name: "job", TimeStart: start.In(time.FixedZone("odd", 90)), TimeEnd: start.Add(time.Minute)}
	// Repeated IDs, a missing TraceID and a late span for an existing trace
	// share a transaction with new, out-of-order traces.
	batch := storage.Batch{Spans: []phos.Snapshot{leaf, fresh, child, single, changed}}
	second, err := db.Ingest(ctx, batch)
	if err != nil || second.MaxSeq != first.MaxSeq+1 {
		t.Fatal(second, err)
	}
	if replay, err := db.Ingest(ctx, batch); err != nil || replay != second {
		t.Fatalf("replay advanced revision to %+v, err=%v", replay, err)
	}
	corrected := leaf
	corrected.Failed = true
	third, err := db.Ingest(ctx, storage.Batch{Spans: []phos.Snapshot{corrected, child}})
	if err != nil || third.MaxSeq != second.MaxSeq+1 {
		t.Fatal(third, err)
	}
	for _, rev := range []storage.Revision{first, second, third} {
		want := map[string]int{"existing": 1}
		if rev != first {
			want = map[string]int{"existing": 2, "fresh": 2, "solo": 1}
		}
		page, err := db.Search(ctx, storage.Query{}, rev)
		if err != nil || len(page.Summaries) != len(want) {
			t.Fatalf("revision %d: %+v, err=%v", rev.MaxSeq, page, err)
		}
		for _, got := range page.Summaries {
			spans, err := db.Trace(ctx, got.TraceID, rev)
			if err != nil || len(spans) != want[got.TraceID] {
				t.Fatalf("trace %s: %d spans, err=%v", got.TraceID, len(spans), err)
			}
			if raw := projection.Summarize(spans); got != raw {
				t.Fatalf("revision %d: stored %+v, recomputed %+v", rev.MaxSeq, got, raw)
			}
			if got.TraceID == "fresh" && (got.Name != "api:write" || got.RootStatus != "HTTP 201" || got.Errors != int(rev.MaxSeq-2)) {
				t.Fatalf("incorrect correction: %+v", got)
			}
		}
	}
}

func TestOversizedNewTraceRollsBack(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "limit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	spans := make([]phos.Snapshot, 25_001)
	for i := range spans {
		spans[i] = phos.Snapshot{TraceID: "large", ID: strconv.Itoa(i)}
	}
	batch := storage.Batch{Spans: spans, Checkpoint: &storage.Checkpoint{Name: "source", Sequence: 1}}
	var limit *storage.TraceLimitError
	if _, err := db.Ingest(ctx, batch); !errors.Is(err, storage.ErrLimit) || !errors.As(err, &limit) ||
		limit.TraceID != "large" || len(limit.RejectedIDs) != 1 || limit.RejectedIDs[0] != "25000" {
		t.Fatalf("expected the 25,001st span to exceed the limit, got %v", err)
	}
	if cp, err := db.Checkpoint(ctx, "source"); err != nil || cp.Sequence != 0 {
		t.Fatal(cp, err)
	}
	batch.Spans = spans[:2]
	if rev, err := db.Ingest(ctx, batch); err != nil || rev.MaxSeq != 1 {
		t.Fatalf("retry: %+v, err=%v", rev, err)
	}
}
