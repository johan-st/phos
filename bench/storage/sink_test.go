package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/benchtrace"
	phosjs "github.com/johan-st/phos/jetstream"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/sqlite"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Keep the real consumer's lock and KV cache. Signal only after the archive
// has committed both the delivery and its checkpoint.
type observedStore struct {
	*sqlite.Store
	committed chan uint64
}

func (s *observedStore) Ingest(ctx context.Context, batch storage.Batch) (storage.Revision, error) {
	r, err := s.Store.Ingest(ctx, batch)
	if err == nil && batch.Checkpoint != nil {
		select {
		case s.committed <- batch.Checkpoint.Sequence:
		case <-ctx.Done():
		}
	}
	return r, err
}

func startConsumer(t testing.TB, nc *nats.Conn, db *sqlite.Store) func(uint64) error {
	t.Helper()
	store := &observedStore{db, make(chan uint64, 1)}
	c, err := phosjs.NewConsumer(t.Context(), nc, "bench", store)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = c.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		if !errors.Is(runErr, context.Canceled) {
			t.Errorf("consumer stopped: %v", runErr)
		}
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return func(want uint64) error {
		select {
		case got := <-store.committed:
			if got != want {
				return fmt.Errorf("checkpoint %d, want %d", got, want)
			}
			return nil
		case <-done:
			return fmt.Errorf("consumer stopped: %v", runErr)
		case <-time.After(30 * time.Second):
			return fmt.Errorf("checkpoint %d timed out: %+v", want, c.Health())
		}
	}
}

func openArchive(t testing.TB) *sqlite.Store {
	t.Helper()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestJetStreamArchive(t *testing.T) {
	ctx := t.Context()
	db := openArchive(t)
	nc := openServer(t, true)
	publisher, err := phosjs.NewPublisher(ctx, nc, "bench")
	if err != nil {
		t.Fatal(err)
	}
	wait := startConsumer(t, nc, db)
	spans := benchtrace.Spans(0, 2)
	// Complete a partial trace, add a new one and replay both.
	for i, batch := range [][]phos.Snapshot{spans[:8], spans[8:], spans} {
		if err := publisher.WriteBatch(ctx, batch); err != nil {
			t.Fatal(err)
		}
		if err := wait(uint64(i + 1)); err != nil {
			t.Fatal(err)
		}
	}
	if cp, err := db.Checkpoint(ctx, "nats:bench"); err != nil || cp.Sequence != 3 {
		t.Fatal(cp, err)
	}
	if rev, err := db.Revision(ctx); err != nil || rev.MaxSeq != 2 {
		t.Fatal(rev, err)
	}
	benchtrace.CheckArchive(t, db, len(spans))
}

func BenchmarkSink(b *testing.B) {
	for _, size := range []int{1, benchtrace.TraceSize, 256} {
		for _, path := range []string{"SQLite", "JetStreamPublish", "JetStreamToSQLite"} {
			b.Run(fmt.Sprintf("spans=%d/%s", size, path), func(b *testing.B) {
				ctx := b.Context()
				var sink storage.Sink
				var db *sqlite.Store
				var stream jetstream.Stream
				var wait func(uint64) error
				if path != "JetStreamPublish" {
					db = openArchive(b)
					sink = storage.NewSink(db)
				}
				if path != "SQLite" {
					nc := openServer(b, true)
					var err error
					sink, err = phosjs.NewPublisher(ctx, nc, "bench")
					if err != nil {
						b.Fatal(err)
					}
					js, err := jetstream.New(nc)
					if err != nil {
						b.Fatal(err)
					}
					stream, err = js.Stream(ctx, phosjs.StreamName)
					if err != nil {
						b.Fatal(err)
					}
					if db != nil {
						wait = startConsumer(b, nc, db)
					}
				}
				var batches uint64
				benchtrace.Writes(b, size, func(spans []phos.Snapshot) error {
					if err := sink.WriteBatch(ctx, spans); err != nil {
						return err
					}
					batches++
					if wait != nil {
						return wait(batches)
					}
					return nil
				})
				if stream != nil {
					info, err := stream.Info(ctx)
					if err != nil || info.State.Msgs != uint64(b.N) {
						b.Fatalf("expected %d stream messages, info=%+v err=%v", b.N, info, err)
					}
				}
				if db != nil {
					benchtrace.CheckArchive(b, db, b.N*size)
				}
			})
		}
	}
}
