package sqlstore

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/storage"
)

func TestLostWriterSession(t *testing.T) {
	dsn, name := testserver.Postgres(t)
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	schema := testserver.Schema(name)
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	session, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("test connection failed")
	}
	defer session.Close()
	if _, err = session.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	if _, err = session.ExecContext(ctx, "SELECT pg_advisory_lock(hashtextextended($1,0))", name); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, db, session, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b := storage.Batch{Spans: []phos.Snapshot{{ID: "one"}}, Checkpoint: &storage.Checkpoint{Name: "stream", Sequence: 1}}
	rev, err := s.Ingest(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the driver discarding this specific physical connection.
	if err := session.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	b.Spans[0].ID = "two"
	b.Checkpoint.Sequence = 2
	for range 2 {
		if _, err = s.Ingest(ctx, b); !errors.Is(err, storage.ErrWriterLost) {
			t.Fatal("writer accepted work after losing its session", err)
		}
	}
	if got, err := s.Revision(ctx); err != nil || got != rev {
		t.Fatal(got, err)
	}
	if cp, err := s.Checkpoint(ctx, "stream"); err != nil || cp.Sequence != 1 {
		t.Fatal(cp, err)
	}
}
