package batch_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/exporter/batch"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/sqlite"
)

type sink func(context.Context, []phos.Snapshot) error

func (f sink) WriteBatch(ctx context.Context, s []phos.Snapshot) error { return f(ctx, s) }

func TestGlobalAndDirect(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	exp := batch.New(storage.NewSink(db))
	restore := phos.SetExporter(exp)
	defer restore()
	parent, span := phos.NewSpan(ctx, "api:request")
	_, child := phos.NewSpan(parent, "db:query")
	child.End()
	span.End()
	if err = exp.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if err = exp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := db.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spans, e := db.Trace(ctx, span.Snapshot().TraceID, r)
	if e != nil || len(spans) != 2 || exp.Stats().Written != 2 {
		t.Fatal(e, len(spans), exp.Stats())
	}
	if err = storage.NewSink(db).WriteBatch(ctx, []phos.Snapshot{{}}); !errors.Is(err, storage.ErrInvalidBatch) {
		t.Fatal(err)
	}
}

func TestOverflowAndShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e := batch.NewWithConfig(sink(func(ctx context.Context, s []phos.Snapshot) error {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}), batch.Config{Capacity: 2, BatchSize: 1})
	e.Export(phos.Snapshot{})
	<-entered
	for range 4 {
		e.Export(phos.Snapshot{})
	}
	if stats := e.Stats(); stats.Accepted != 3 || stats.Dropped != 2 {
		t.Fatal(stats)
	}
	close(release)
	if err := e.Flush(context.Background()); err == nil {
		t.Fatal("loss was not reported")
	}
	if err := e.Shutdown(context.Background()); err == nil {
		t.Fatal("shutdown hid loss")
	}
	e.Export(phos.Snapshot{})
	if stats := e.Stats(); stats.Dropped != 3 || stats.Written != 3 {
		t.Fatal(stats)
	}
}

func TestRetriesAndPermanentErrors(t *testing.T) {
	var calls atomic.Int32
	e := batch.New(sink(func(context.Context, []phos.Snapshot) error {
		switch calls.Add(1) {
		case 1:
			return errors.New("unavailable")
		case 2:
			return nil
		default:
			return storage.ErrInvalidBatch
		}
	}))
	e.Export(phos.Snapshot{})
	if err := e.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.Export(phos.Snapshot{})
	if err := e.Shutdown(context.Background()); !errors.Is(err, storage.ErrInvalidBatch) {
		t.Fatal(err)
	}
	if s := e.Stats(); s.Written != 1 || s.Failed != 1 || calls.Load() != 3 {
		t.Fatal(s, calls.Load())
	}
}

func TestConcurrentExportFlushShutdown(t *testing.T) {
	e := batch.NewWithConfig(sink(func(context.Context, []phos.Snapshot) error { return nil }), batch.Config{BatchSize: 7, FlushInterval: time.Millisecond})
	var g sync.WaitGroup
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for range 10 {
		g.Go(func() {
			for i := range 100 {
				e.Export(phos.Snapshot{})
				if i%10 == 0 {
					_ = e.Flush(ctx)
				}
			}
		})
	}
	g.Go(func() { _ = e.Shutdown(ctx) })
	g.Wait()
	_ = e.Shutdown(ctx)
	s := e.Stats()
	if ctx.Err() != nil || s.Written+s.Dropped != 1000 || s.Accepted != s.Written {
		t.Fatal(s, ctx.Err())
	}
}

func TestCancelledWrite(t *testing.T) {
	e := batch.NewWithConfig(sink(func(ctx context.Context, _ []phos.Snapshot) error { <-ctx.Done(); return ctx.Err() }), batch.Config{WriteTimeout: 20 * time.Millisecond})
	e.Export(phos.Snapshot{})
	if err := e.Shutdown(context.Background()); !errors.Is(err, context.DeadlineExceeded) || e.Stats().Failed != 1 {
		t.Fatal(err, e.Stats())
	}
}

func TestPartialWrite(t *testing.T) {
	var calls int
	e := batch.New(sink(func(_ context.Context, spans []phos.Snapshot) error {
		calls++
		switch calls {
		case 1:
			return &storage.PartialWriteError{Written: 1, Err: errors.New("connection lost")}
		case 2:
			if len(spans) != 2 || spans[0].ID != "b" {
				t.Error("replayed confirmed prefix", spans)
			}
			return &storage.PartialWriteError{Written: 1, Err: storage.ErrLimit}
		default:
			t.Error("retried a permanent failure")
			return nil
		}
	}))
	for _, id := range []string{"a", "b", "c"} {
		e.Export(phos.Snapshot{ID: id})
	}
	if err := e.Shutdown(context.Background()); !errors.Is(err, storage.ErrLimit) {
		t.Fatal(err)
	}
	if stats := e.Stats(); stats.Written != 2 || stats.Failed != 1 || calls != 2 {
		t.Fatal(stats, calls)
	}
}

func TestAcknowledgedWriteReportsMetadataFailureWithoutRetry(t *testing.T) {
	calls := 0
	failure := errors.New("position update failed")
	exp := batch.New(sink(func(_ context.Context, spans []phos.Snapshot) error {
		calls++
		return &storage.PartialWriteError{Written: len(spans), Err: failure}
	}))
	exp.Export(phos.Snapshot{ID: "confirmed"})
	if err := exp.Flush(t.Context()); !errors.Is(err, failure) {
		t.Error("flush hid metadata failure", err)
	}
	if err := exp.Shutdown(t.Context()); !errors.Is(err, failure) {
		t.Error("shutdown hid metadata failure", err)
	}
	if stats := exp.Stats(); stats.Written != 1 || stats.Failed != 0 || calls != 1 {
		t.Fatal(stats, calls)
	}
}

func TestTraceLimitKeepsUnrelatedSpans(t *testing.T) {
	var calls int
	exp := batch.NewWithConfig(sink(func(_ context.Context, spans []phos.Snapshot) error {
		calls++
		if calls == 1 {
			return &storage.TraceLimitError{TraceID: "large", RejectedIDs: []string{"same"}}
		}
		if len(spans) != 1 || spans[0].TraceID != "other" {
			t.Errorf("incorrect retry: %+v", spans)
		}
		return nil
	}), batch.Config{FlushInterval: time.Hour})
	for _, trace := range []string{"large", "other", "large"} {
		exp.Export(phos.Snapshot{TraceID: trace, ID: "same"})
	}
	if err := exp.Flush(t.Context()); !errors.Is(err, storage.ErrLimit) {
		t.Error("flush hid skipped spans", err)
	}
	if err := exp.Shutdown(t.Context()); !errors.Is(err, storage.ErrLimit) {
		t.Error("shutdown hid skipped spans", err)
	}
	if got := exp.Stats(); got.Accepted != 3 || got.Written != 1 || got.Failed != 2 || calls != 2 {
		t.Fatal(got, calls)
	}
}

func TestDrainAndShutdown(t *testing.T) {
	// Phos shutdown permanently closes root admission for this process.
	if os.Getenv("PHOS_TEST_DRAIN_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDrainAndShutdown$")
		cmd.Env = append(os.Environ(), "PHOS_TEST_DRAIN_CHILD=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	e := batch.New(sink(func(context.Context, []phos.Snapshot) error { return nil }))
	restore := phos.SetExporter(e)
	defer restore()
	parent, root := phos.NewSpan(ctx, "root")
	_, child := phos.NewSpan(parent, "child")
	time.AfterFunc(20*time.Millisecond, func() { child.End(); root.End() })
	if err := e.DrainAndShutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if s := e.Stats(); s.Written != 2 || s.Dropped != 0 {
		t.Fatal(s)
	}
}
