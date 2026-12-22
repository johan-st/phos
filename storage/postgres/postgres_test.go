package postgres_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/postgres"
	"github.com/johan-st/phos/storage/storagetest"
)

func TestStore(t *testing.T) {
	dsn, name := testserver.Postgres(t)
	storagetest.Run(t, func() (storage.Store, error) { return postgres.Open(context.Background(), dsn, name) })
}

func TestWriterSession(t *testing.T) {
	dsn, name := testserver.Postgres(t)
	ctx := context.Background()
	reader, err := postgres.OpenReader(ctx, dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := postgres.Open(ctx, dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	anotherReader, err := postgres.OpenReader(ctx, dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	defer anotherReader.Close()
	if _, err = reader.Ingest(ctx, storage.Batch{}); !errors.Is(err, storage.ErrReadOnly) {
		t.Fatal(err)
	}
	if another, e := postgres.Open(ctx, dsn, name); !errors.Is(e, storage.ErrWriterBusy) {
		if another != nil {
			another.Close()
		}
		t.Fatalf("duplicate writer: %v", e)
	}
	if err = storage.NewSink(writer).WriteBatch(ctx, []phos.Snapshot{{TraceID: "a", ID: "one"}}); err != nil {
		t.Fatal(err)
	}
	rev, e := reader.Revision(ctx)
	if e != nil || rev.MaxSeq != 1 {
		t.Fatal(rev, e)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	next, e := postgres.Open(ctx, dsn, name)
	if e != nil {
		t.Fatal(e)
	}
	next.Close()
}

func TestInvalidDSN(t *testing.T) {
	_, err := postgres.Open(context.Background(), "postgres://u:supersecret@%zz", "demo")
	if err == nil || strings.Contains(err.Error(), "supersecret") {
		t.Fatal("DSN was not rejected safely")
	}
}

func BenchmarkArchive100000(b *testing.B) {
	if os.Getenv("PHOS_TEST_POSTGRES_DSN") == "" {
		b.Skip("needs PostgreSQL")
	}
	storagetest.Benchmark(b, func(b *testing.B) (storage.Store, error) {
		dsn, name := testserver.Postgres(b)
		return postgres.Open(context.Background(), dsn, name)
	})
}
