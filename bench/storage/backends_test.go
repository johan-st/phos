package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	_ "modernc.org/sqlite"
)

type snapshot struct {
	id   string
	data []byte
}

type backend interface {
	write(context.Context, []byte, []snapshot) error
	lookup(context.Context, string) ([]byte, error)
	window(context.Context, []string) ([]byte, error)
	batches(context.Context) (uint64, error)
}

type sqliteStore struct {
	db               *sql.DB
	insert, put, get *sql.Stmt
}

func openSQLite(t testing.TB, syncAlways bool) backend {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "traces.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	db.SetMaxOpenConns(1)
	mode, wantLevel := "NORMAL", 1
	if syncAlways {
		mode, wantLevel = "FULL", 2
	}
	var journal string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&journal); err != nil || journal != "wal" {
		t.Fatalf("journal mode %q, err=%v", journal, err)
	}
	if _, err := db.Exec("PRAGMA synchronous=" + mode + `;
		CREATE TABLE events(seq INTEGER PRIMARY KEY, payload BLOB NOT NULL);
		CREATE TABLE snapshots(id TEXT PRIMARY KEY, payload BLOB NOT NULL);`); err != nil {
		t.Fatal(err)
	}
	var syncLevel int
	if err := db.QueryRow("PRAGMA synchronous").Scan(&syncLevel); err != nil || syncLevel != wantLevel {
		t.Fatalf("expected synchronous=%s, got %d, err=%v", mode, syncLevel, err)
	}
	prepare := func(query string) *sql.Stmt {
		stmt, err := db.Prepare(query)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stmt.Close() })
		return stmt
	}
	return &sqliteStore{
		db:     db,
		insert: prepare("INSERT INTO events(payload) VALUES (?)"),
		put:    prepare("INSERT INTO snapshots VALUES (?,?) ON CONFLICT(id) DO UPDATE SET payload=excluded.payload"),
		get:    prepare("SELECT payload FROM snapshots WHERE id=?"),
	}
}

func (s *sqliteStore) write(ctx context.Context, data []byte, snapshots []snapshot) error {
	if len(snapshots) == 0 {
		_, err := s.insert.ExecContext(ctx, data)
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.StmtContext(ctx, s.insert).ExecContext(ctx, data); err != nil {
		return err
	}
	put := tx.StmtContext(ctx, s.put)
	for _, snap := range snapshots {
		if _, err := put.ExecContext(ctx, snap.id, snap.data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *sqliteStore) lookup(ctx context.Context, id string) ([]byte, error) {
	var data []byte
	err := s.get.QueryRowContext(ctx, id).Scan(&data)
	return data, err
}

func (s *sqliteStore) batches(ctx context.Context) (uint64, error) {
	var n uint64
	err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM events").Scan(&n)
	return n, err
}

type natsStore struct {
	js     jetstream.JetStream
	stream jetstream.Stream
	kv     jetstream.KeyValue
}

func openServer(t testing.TB, syncAlways bool) *nats.Conn {
	t.Helper()
	srv, err := server.NewServer(&server.Options{
		DontListen: true, NoLog: true, NoSigs: true,
		JetStream: true, StoreDir: t.TempDir(), SyncAlways: syncAlways,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.Start()
	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("embedded NATS failed to start")
	}
	nc, err := nats.Connect("", nats.InProcessServer(srv), nats.NoReconnect())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	return nc
}

func openNATS(t testing.TB, syncAlways bool) backend {
	t.Helper()
	nc := openServer(t, syncAlways)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.CreateStream(t.Context(), jetstream.StreamConfig{
		Name: "EVENTS", Subjects: []string{"phos.spans"}, Storage: jetstream.FileStorage, Replicas: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{
		Bucket: "TRACES", History: 1, Storage: jetstream.FileStorage, Replicas: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &natsStore{js, stream, kv}
}

func (s *natsStore) write(ctx context.Context, data []byte, snapshots []snapshot) error {
	if _, err := s.js.Publish(ctx, "phos.spans", data); err != nil {
		return err
	}
	for _, snap := range snapshots {
		if _, err := s.kv.Put(ctx, snap.id, snap.data); err != nil {
			return err
		}
	}
	return nil
}

func (s *natsStore) lookup(ctx context.Context, id string) ([]byte, error) {
	entry, err := s.kv.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return entry.Value(), nil
}

func (s *natsStore) batches(ctx context.Context) (uint64, error) {
	info, err := s.stream.Info(ctx)
	if err != nil {
		return 0, err
	}
	return info.State.Msgs, nil
}
