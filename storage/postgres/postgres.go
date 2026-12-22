// Package postgres stores an archive in its own schema, with one writer per archive.
package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/johan-st/phos/internal/sqlstore"
	"github.com/johan-st/phos/storage"
)

type Store struct {
	*sqlstore.Store
	consumer atomic.Bool
}

// AcquireConsumer restricts the session owning the writer lock to one pull loop.
func (s *Store) AcquireConsumer() (func() error, error) {
	if !s.consumer.CompareAndSwap(false, true) {
		return nil, storage.ErrWriterBusy
	}
	return func() error { s.consumer.Store(false); return nil }, nil
}

func wrap(s *sqlstore.Store, err error) (*Store, error) {
	if err != nil {
		return nil, err
	}
	return &Store{Store: s}, nil
}

// Open reserves the writer session for the lifetime of the returned Store.
// A session-affine connection is required. The DSN is never returned in errors.
func Open(ctx context.Context, dsn, archive string) (*Store, error) {
	return open(ctx, dsn, archive, false)
}

// OpenReader shares an archive without holding a writer lock. The first
// opener needs permission to initialize the schema.
func OpenReader(ctx context.Context, dsn, archive string) (*Store, error) {
	return open(ctx, dsn, archive, true)
}

func open(ctx context.Context, dsn, archive string, readOnly bool) (*Store, error) {
	if dsn == "" || archive == "" {
		return nil, errors.New("PostgreSQL requires a DSN and archive name")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL DSN")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	digest := sha256.Sum256([]byte("phos:" + archive))
	schema := fmt.Sprintf("phos_%x", digest[:16])
	cfg.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(12)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, errors.New("PostgreSQL connection failed")
	}
	if readOnly {
		var initialized bool
		if err = db.QueryRowContext(ctx, "SELECT to_regclass('dashboard_state') IS NOT NULL").Scan(&initialized); err != nil {
			db.Close()
			return nil, err
		}
		if !initialized {
			bootstrap, err := Open(ctx, dsn, archive)
			if err == nil {
				err = bootstrap.Close()
			}
			if err != nil {
				db.Close()
				return nil, err
			}
		}
		return wrap(sqlstore.Open(ctx, db, nil, true))
	}
	session, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, errors.New("PostgreSQL writer connection failed")
	}
	var locked bool
	err = session.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", int64(binary.BigEndian.Uint64(digest[:8]))).Scan(&locked)
	if err == nil && !locked {
		err = storage.ErrWriterBusy
	}
	if err == nil {
		_, err = session.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+schema)
	}
	if err != nil {
		session.Close()
		db.Close()
		return nil, err
	}
	return wrap(sqlstore.Open(ctx, db, session, false))
}
