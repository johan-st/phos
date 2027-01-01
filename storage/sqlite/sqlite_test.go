package sqlite_test

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/sqlite"
	"github.com/johan-st/phos/storage/storagetest"
)

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive #1 %20 世界.db")
	storagetest.Run(t, func() (storage.Store, error) { return sqlite.Open(path) })
}

func TestExistingArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE dashboard_state(id INTEGER PRIMARY KEY,version INTEGER,epoch TEXT,seq INTEGER,origin TEXT,notice TEXT);
 INSERT INTO dashboard_state VALUES(1,1,'original',17,'test','old notice');
 CREATE TABLE dashboard_checkpoints(name TEXT PRIMARY KEY,value TEXT NOT NULL);
 INSERT INTO dashboard_checkpoints VALUES('input','resume')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if r, e := s.Revision(context.Background()); e != nil || r.Epoch != "original" || r.MaxSeq != 17 {
		t.Fatal(r, e)
	}
	if cp, e := s.Checkpoint(context.Background(), "input"); e != nil || cp.Value != "resume" {
		t.Fatal(cp, e)
	}
}

func TestCorrectionInLegacyNamespaceBucket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-namespace.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	start := time.Unix(1_730_001_000, 0).UTC()
	p := phos.Snapshot{TraceID: "original", ID: "span", Name: "web:join", TimeStart: start,
		Attrs: []slog.Attr{slog.String("service.namespace", "shop")}}
	ingest := func(span phos.Snapshot) storage.Revision {
		t.Helper()
		rev, err := db.Ingest(ctx, storage.Batch{Spans: []phos.Snapshot{span}})
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	ingest(p)
	// Older archives stored the attribute on each span but omitted it from the bucket.
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(`UPDATE dashboard_buckets SET raw=CAST(json_remove(CAST(raw AS TEXT),'$.Namespaces') AS BLOB)`); err != nil {
		t.Fatal(err)
	}
	next := p
	next.TraceID = "new"
	ingest(next)
	p.Attrs = []slog.Attr{slog.String("service.namespace", "billing")}
	rev := ingest(p)
	q := storage.Query{From: start.UnixMilli(), To: start.Add(time.Minute).UnixMilli()}
	buckets, err := db.Buckets(ctx, q, rev)
	if err != nil {
		t.Fatal(err)
	}
	got := buckets[0].Stats.Services.Values
	if len(got) != 2 || got[0].ServiceNamespace != "billing" || got[1].ServiceNamespace != "shop" || got[0].Count != 1 || got[1].Count != 1 {
		t.Fatalf("correcting an older span changed the new span's service: %+v", got)
	}
}

func TestCorrectionUsesOriginalBucketKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	start := time.Unix(1_730_001_000, 0).UTC()
	p := phos.Snapshot{TraceID: "trace", ID: "span", Name: "billing:charge", TimeStart: start.Add(123 * time.Millisecond)}
	if _, err := db.Ingest(ctx, storage.Batch{Spans: []phos.Snapshot{p}}); err != nil {
		t.Fatal(err)
	}
	// Older writers could index the unresolved names while storing the resolved snapshot.
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if _, err := legacy.Exec(`UPDATE dashboard_spans SET service='legacy',operation='unresolved';
		UPDATE dashboard_buckets SET service='legacy',operation='unresolved'`); err != nil {
		t.Fatal(err)
	}
	p.Name = "orders:submit"
	rev, err := db.Ingest(ctx, storage.Batch{Spans: []phos.Snapshot{p}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		service, operation string
		want               int
	}{
		{"legacy", "unresolved", 0},
		{"billing", "charge", 0},
		{"orders", "submit", 1},
	} {
		q := storage.Query{From: start.UnixMilli(), To: start.Add(time.Minute).UnixMilli(), Service: tc.service, Operation: tc.operation}
		buckets, err := db.Buckets(ctx, q, rev)
		if err != nil {
			t.Fatal(err)
		}
		if got := buckets[0].Spans; got != tc.want {
			t.Errorf("%s/%s: got %d spans, want %d", tc.service, tc.operation, got, tc.want)
		}
	}
}

func BenchmarkArchive100000(b *testing.B) {
	storagetest.Benchmark(b, func(b *testing.B) (storage.Store, error) { return sqlite.Open(filepath.Join(b.TempDir(), "bench.db")) })
}

func TestRollbackAtCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	b := storage.Batch{Spans: []phos.Snapshot{{ID: "one", TraceID: "trace"}}, Checkpoint: &storage.Checkpoint{Name: "cursor", Value: "first"}}
	first, err := db.Ingest(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	fault, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer fault.Close()
	if _, err := fault.Exec(`CREATE TRIGGER fail_cursor BEFORE UPDATE ON dashboard_checkpoints
		WHEN NEW.name='cursor' BEGIN SELECT RAISE(ABORT,'checkpoint error'); END`); err != nil {
		t.Fatal(err)
	}
	b.Checkpoint.Value = "bad"
	b.Spans[0].Failed = true
	if _, err = db.Ingest(ctx, b); err == nil {
		t.Fatal("commit should have failed")
	}
	r, err := db.Revision(ctx)
	if err != nil || r != first {
		t.Fatal("revision advanced", r, err)
	}
	if cp, e := db.Checkpoint(ctx, "cursor"); e != nil || cp.Value != "first" {
		t.Fatal(cp, e)
	}
	if _, err = fault.Exec("DROP TRIGGER fail_cursor"); err != nil {
		t.Fatal(err)
	}
	r, err = db.Ingest(ctx, b)
	if err != nil || r.MaxSeq != 2 {
		t.Fatal("retry failed", r, err)
	}
	if spans, e := db.Trace(ctx, "trace", r); e != nil || len(spans) != 1 || !spans[0].Failed {
		t.Fatal(spans, e)
	}
}
