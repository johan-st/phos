// Package storagetest checks backend behavior against a common archive contract.
package storagetest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/storage"
)

// Run calls open twice on the same initially empty archive.
func Run(t *testing.T, open func() (storage.Store, error)) {
	t.Helper()
	ctx := context.Background()
	s, err := open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			s.Close()
		}
	}()
	start := time.Unix(1730000000, 0).UTC()
	a := phos.Snapshot{TraceID: "a", ID: "one", Name: "K:load", TimeStart: start, TimeEnd: start.Add(time.Millisecond), Attrs: []slog.Attr{slog.String("region", "north")}}
	child := phos.Snapshot{TraceID: "a", ID: "child", ParentID: "one", Name: "db:query", TimeStart: start.Add(time.Second), TimeEnd: start.Add(time.Second + time.Millisecond)}
	b := phos.Snapshot{TraceID: "b", ID: "one", Name: "svc:request", TimeStart: start.Add(time.Second), TimeEnd: start.Add(2 * time.Second), Failed: true}
	batch := storage.Batch{Spans: []phos.Snapshot{a, child, b}, Source: "test", Checkpoint: &storage.Checkpoint{Name: "cursor", Value: "first", Sequence: 1}}
	first, err := s.Ingest(ctx, batch)
	if err != nil || first.MaxSeq != 1 || first.Epoch == "" {
		t.Fatalf("first: %+v %v", first, err)
	}
	replay := batch
	replay.Checkpoint = nil
	if r, err := s.Ingest(ctx, replay); err != nil || r != first {
		t.Fatalf("duplicate: %+v %v", r, err)
	}
	if _, err := s.Ingest(ctx, storage.Batch{Source: "other", Spans: []phos.Snapshot{a}}); !errors.Is(err, storage.ErrOrigin) {
		t.Fatalf("mixed source: %v", err)
	}
	if _, err := s.Ingest(ctx, storage.Batch{Checkpoint: &storage.Checkpoint{Name: "cursor", Sequence: 9}}); !errors.Is(err, storage.ErrOrigin) {
		t.Fatalf("anonymous checkpoint crossed source boundary: %v", err)
	}
	bad := batch
	bad.Spans = []phos.Snapshot{{ID: "valid", TraceID: "invalid"}, {}}
	bad.Checkpoint = &storage.Checkpoint{Name: "cursor", Value: "bad", Sequence: 2}
	if _, err = s.Ingest(ctx, bad); err == nil {
		t.Fatal("invalid batch accepted")
	}
	if cp, err := s.Checkpoint(ctx, "cursor"); err != nil || cp != *batch.Checkpoint {
		t.Fatalf("advanced on failure: %+v %v", cp, err)
	}
	if r, err := s.Revision(ctx); err != nil || r != first {
		t.Fatal("failed write changed revision", r, err)
	}
	q := storage.Query{From: start.UnixMilli(), To: start.Add(time.Minute).UnixMilli(), Limit: 1}
	page, err := s.Search(ctx, q, first)
	if err != nil || page.Total != 2 || len(page.Summaries) != 1 || page.Summaries[0].TraceID != "b" || page.Summaries[0].Errors != 1 {
		t.Fatalf("page one: %+v %v", page, err)
	}
	if all, e := s.Search(ctx, storage.Query{}, first); e != nil || all.Total != 2 {
		t.Fatal("all-history search", all, e)
	}
	changed := a
	changed.Name = "worker:fixed"
	changed.TimeStart = start.Add(4 * time.Second)
	changed.TimeEnd = start.Add(5 * time.Second)
	changed.Failed = true
	correction := storage.Batch{Source: "test", Spans: []phos.Snapshot{a, changed, changed}, Checkpoint: &storage.Checkpoint{Name: "cursor", Value: "second", Sequence: 2}}
	readerDone := make(chan error, 1)
	go func() {
		next := q
		next.Offset = 1
		for i := 0; i < 5; i++ {
			p, e := s.Search(ctx, next, first)
			if e != nil || len(p.Summaries) != 1 || p.Summaries[0].TraceID != "a" || p.Summaries[0].Errors != 0 {
				readerDone <- fmt.Errorf("unstable page: %+v %v", p, e)
				return
			}
		}
		readerDone <- nil
	}()
	second, err := s.Ingest(ctx, correction)
	if e := <-readerDone; e != nil {
		t.Fatal(e)
	}
	if err != nil || second.MaxSeq != 2 {
		t.Fatal("correction", second, err)
	}
	correction.Checkpoint = nil
	if r, e := s.Ingest(ctx, correction); e != nil || r != second {
		t.Fatal("multi-update replay", r, e)
	}
	if r, e := s.Ingest(ctx, batch); e != nil || r != second {
		t.Fatal("old delivery reverted correction", r, e)
	}
	for _, rev := range []storage.Revision{first, second} {
		agg, err := projection.Scan(ctx, s, q, rev, projection.Output{})
		if err != nil || agg.Spans != 3 || agg.Errors != int(rev.MaxSeq) {
			t.Fatalf("counts at %v: %d / %d %v", rev, agg.Spans, agg.Errors, err)
		}
		// Hide all optional capabilities to force raw fallback.
		raw, e := projection.Scan(ctx, struct{ storage.Reader }{s}, q, rev, projection.Output{})
		if e != nil || !reflect.DeepEqual(raw, agg) {
			t.Fatal("raw / projected mismatch", rev, e)
		}
		if rollups, ok := s.(storage.Aggregator); ok {
			buckets, e := rollups.Buckets(ctx, q, rev)
			if e != nil || !reflect.DeepEqual(buckets, agg.Buckets) {
				t.Fatal("public buckets mismatch", e)
			}
		}
	}
	for _, test := range []struct {
		query storage.Query
		rev   storage.Revision
		want  int
	}{
		{storage.Query{Service: "k", Operation: "load"}, first, 1},
		{storage.Query{Service: "k"}, second, 0},
		{storage.Query{Attributes: map[string]string{"region": "north"}, Text: "fixed"}, second, 1},
		{storage.Query{TraceID: "a", Errors: "with"}, first, 0},
		{storage.Query{TraceID: "a", Errors: "with"}, second, 1},
		{storage.Query{MinDuration: 2000}, second, 1},
		{storage.Query{Errors: "without"}, second, 0},
	} {
		filter := test.query
		filter.From, filter.To = q.From, q.To
		got, e := s.Search(ctx, filter, test.rev)
		if e != nil || got.Total != test.want {
			t.Errorf("filter %+v got %+v %v", filter, got, e)
		}
	}
	if _, err := s.Search(ctx, q, storage.Revision{Epoch: "another"}); !errors.Is(err, storage.ErrSourceChanged) {
		t.Fatal("accepted foreign revision", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = open()
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Trace(ctx, "a", first)
	if err != nil || len(got) != 2 {
		t.Fatal("historical detail", got, err)
	}
	if after, e := s.Revision(ctx); e != nil || after != second {
		t.Fatal("lost revision", after, e)
	}
	if cp, e := s.Checkpoint(ctx, "cursor"); e != nil || cp.Sequence != 2 || cp.Value != "second" {
		t.Fatal("lost checkpoint", cp, e)
	}
}

// Benchmark uses the dashboard's historical fixture of 1,000 traces with 100 spans each.
func Benchmark(b *testing.B, open func(*testing.B) (storage.Store, error)) {
	ctx := context.Background()
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	spans := make([]phos.Snapshot, 100000)
	for i := range spans {
		start := base.Add(time.Duration(i) * time.Millisecond)
		spans[i] = phos.Snapshot{ID: fmt.Sprint(i), TraceID: fmt.Sprint(i / 100), Name: "svc:operation", TimeStart: start, TimeEnd: start.Add(time.Millisecond)}
	}
	write := func(b *testing.B, s storage.Store) storage.Revision {
		var r storage.Revision
		for i := 0; i < len(spans); i += 256 {
			var err error
			r, err = s.Ingest(ctx, storage.Batch{Spans: spans[i:min(i+256, len(spans))]})
			if err != nil {
				b.Fatal(err)
			}
		}
		return r
	}
	b.Run("ingest", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			s, err := open(b)
			if err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			write(b, s)
			b.StopTimer()
			s.Close()
		}
		b.ReportMetric(100000, "spans/op")
	})
	b.Run("search", func(b *testing.B) {
		s, err := open(b)
		if err != nil {
			b.Fatal(err)
		}
		defer s.Close()
		rev := write(b, s)
		q := storage.Query{From: base.UnixMilli(), To: base.Add(time.Hour).UnixMilli()}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p, e := s.Search(ctx, q, rev)
			if e != nil || p.Total != 1000 {
				b.Fatal(p.Total, e)
			}
		}
	})
}
