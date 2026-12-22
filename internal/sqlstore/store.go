// Package sqlstore implements the revisioned archive common to the SQL drivers.
package sqlstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/storage"
)

const schema = `
 CREATE TABLE IF NOT EXISTS dashboard_state (id INTEGER PRIMARY KEY CHECK(id=1), version INTEGER NOT NULL, epoch TEXT NOT NULL, seq INTEGER NOT NULL, origin TEXT NOT NULL DEFAULT '', notice TEXT NOT NULL DEFAULT '');
 CREATE TABLE IF NOT EXISTS dashboard_spans (trace TEXT NOT NULL,id TEXT NOT NULL,lo INTEGER NOT NULL,hi INTEGER,start INTEGER NOT NULL,service TEXT NOT NULL,operation TEXT NOT NULL,raw BLOB NOT NULL,PRIMARY KEY(trace,id,lo));
 CREATE UNIQUE INDEX IF NOT EXISTS dashboard_spans_current ON dashboard_spans(trace,id) WHERE hi IS NULL;
 CREATE INDEX IF NOT EXISTS dashboard_spans_time ON dashboard_spans(start,lo,hi,trace);
 CREATE TABLE IF NOT EXISTS dashboard_traces (trace TEXT NOT NULL,lo INTEGER NOT NULL,hi INTEGER,raw BLOB NOT NULL,PRIMARY KEY(trace,lo));
 CREATE TABLE IF NOT EXISTS dashboard_buckets (start INTEGER NOT NULL,service TEXT NOT NULL,operation TEXT NOT NULL,lo INTEGER NOT NULL,hi INTEGER,raw BLOB NOT NULL,PRIMARY KEY(start,service,operation,lo));
 CREATE TABLE IF NOT EXISTS dashboard_checkpoints (name TEXT PRIMARY KEY, value TEXT NOT NULL);
 `

type Store struct {
	db *sql.DB
	// All PostgreSQL writes use the same session that owns the advisory lock.
	session  *sql.Conn
	readOnly bool
	writer   sync.Mutex
	cacheMu  sync.RWMutex
	cache    projection.Cache
}

var _ storage.Store = (*Store)(nil)
var _ storage.Aggregator = (*Store)(nil)

// Open takes ownership of db and session, even on failure.
func Open(ctx context.Context, db *sql.DB, session *sql.Conn, readOnly bool) (*Store, error) {
	s := &Store{db: db, session: session, readOnly: readOnly}
	if err := s.init(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) begin(ctx context.Context) (*sql.Tx, error) {
	if s.readOnly {
		return nil, storage.ErrReadOnly
	}
	if s.session != nil {
		tx, err := s.session.BeginTx(ctx, nil)
		if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) {
			return nil, storage.ErrWriterLost
		}
		return tx, err
	}
	return s.db.BeginTx(ctx, nil)
}

func (s *Store) init(ctx context.Context) error {
	var version int
	if !s.readOnly {
		tx, err := s.begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		ddl := schema
		if s.session != nil {
			ddl = strings.NewReplacer("INTEGER", "BIGINT", "BLOB", "BYTEA", "TEXT", "TEXT COLLATE \"C\"").Replace(ddl)
			ddl += `CREATE INDEX IF NOT EXISTS dashboard_service_time ON dashboard_spans(service,start) WHERE hi IS NULL;
          CREATE INDEX IF NOT EXISTS dashboard_bucket_time ON dashboard_buckets(start,service,operation) WHERE hi IS NULL;`
		}
		for _, statement := range strings.Split(ddl, ";") {
			if strings.TrimSpace(statement) == "" {
				continue
			}
			if _, err = tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO dashboard_state(id,version,epoch,seq) VALUES(1,1,$1,0) ON CONFLICT(id) DO NOTHING`, uuid.NewString()); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, "SELECT version FROM dashboard_state WHERE id=1").Scan(&version); err != nil {
			return err
		}
		if version != 1 {
			return fmt.Errorf("unsupported dashboard database version %d", version)
		}
		return tx.Commit()
	}
	if err := s.db.QueryRowContext(ctx, "SELECT version FROM dashboard_state WHERE id=1").Scan(&version); err != nil {
		return err
	}
	if version != 1 {
		return fmt.Errorf("unsupported dashboard database version %d", version)
	}
	return nil
}

func (s *Store) Close() error {
	s.writer.Lock()
	defer s.writer.Unlock()
	// Close the pool before returning the locked connection so it is destroyed.
	err := s.db.Close()
	if s.session != nil {
		if e := s.session.Close(); !errors.Is(e, sql.ErrConnDone) {
			err = errors.Join(err, e)
		}
	}
	return err
}

func (s *Store) Source(ctx context.Context) (origin, notice string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT origin,notice FROM dashboard_state WHERE id=1").Scan(&origin, &notice)
	return
}

func (s *Store) Revision(ctx context.Context) (r storage.Revision, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT epoch,seq FROM dashboard_state WHERE id=1").Scan(&r.Epoch, &r.MaxSeq)
	return
}

func (s *Store) validate(ctx context.Context, r storage.Revision) error {
	got, err := s.Revision(ctx)
	if err != nil {
		return err
	}
	if got.Epoch != r.Epoch || got.MaxSeq < r.MaxSeq || r.MaxSeq < 0 {
		return storage.ErrSourceChanged
	}
	return nil
}
