// Package sqlite opens the embedded Phos archive, including existing version 1 files.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
	"github.com/johan-st/phos/internal/sqliteuri"
	"github.com/johan-st/phos/internal/sqlstore"
	"github.com/johan-st/phos/storage"
	_ "modernc.org/sqlite"
)

type Store struct {
	*sqlstore.Store
	path string
}

// AcquireConsumer reserves the archive across processes without blocking readers.
// Keep the lock file in place so every process locks the same inode.
func (s *Store) AcquireConsumer() (func() error, error) {
	lock := flock.New(s.path + ".consumer.lock")
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, storage.ErrWriterBusy
	}
	return lock.Unlock, nil
}

func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("empty SQLite path")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(abs), 0755); err != nil {
		return nil, err
	}
	u := sqliteuri.File(abs)
	// Inspect existing files read-only before applying any connection pragmas.
	if _, statErr := os.Stat(abs); statErr == nil {
		probeURL := u
		probeURL.RawQuery = "mode=ro"
		probe, e := sql.Open("sqlite", probeURL.String())
		if e != nil {
			return nil, e
		}
		var tables, owned int
		e = probe.QueryRow(`SELECT count(*),COALESCE(sum(name='dashboard_state'),0) FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables, &owned)
		probe.Close()
		if e != nil {
			return nil, e
		}
		if tables > 0 && owned == 0 {
			return nil, errors.New("dashboard database must be separate from existing databases")
		}
	} else if !os.IsNotExist(statErr) {
		return nil, statErr
	}
	u.RawQuery = url.Values{"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "synchronous(FULL)"}}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	fail := func(e error) (*Store, error) { db.Close(); return nil, e }
	var legacy int
	if err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='spans_v2'`).Scan(&legacy); err != nil {
		return fail(err)
	}
	if legacy != 0 {
		return fail(errors.New("dashboard database must be separate from the agent trace database"))
	}

	archive, err := sqlstore.Open(context.Background(), db, nil, false)
	if err != nil {
		return nil, err
	}
	return &Store{Store: archive, path: abs}, nil
}
