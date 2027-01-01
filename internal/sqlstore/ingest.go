package sqlstore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
)

const seqPrefix = "phos:sequence:"

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Store) Checkpoint(ctx context.Context, name string) (storage.Checkpoint, error) {
	return checkpoint(ctx, s.db, name)
}

func checkpoint(ctx context.Context, db rowReader, name string) (storage.Checkpoint, error) {
	var seq string
	cp := storage.Checkpoint{Name: name}
	err := db.QueryRowContext(ctx, `SELECT a.value,COALESCE(b.value,'0') FROM dashboard_checkpoints a LEFT JOIN dashboard_checkpoints b ON b.name=$1 WHERE a.name=$2`, seqPrefix+name, name).Scan(&cp.Value, &seq)
	if errors.Is(err, sql.ErrNoRows) {
		return cp, nil
	}
	if err == nil {
		cp.Sequence, err = strconv.ParseUint(seq, 10, 64)
	}
	return cp, err
}

func save(ctx context.Context, tx *sql.Tx, name, value string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO dashboard_checkpoints VALUES($1,$2) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, name, value)
	return err
}

// Indexes, summaries and buckets must agree with the persisted snapshot.
// Reuse the encoded values for dynamic attributes so LogValue runs only once.
func projectionSpan(p phos.Snapshot, raw []byte) (phos.Snapshot, error) {
	if needsDecode(p) {
		return tracejsonl.Unmarshal(raw)
	}
	// JSON preserves wall time only. Discard monotonic readings for durations.
	p.TimeStart = p.TimeStart.Round(0)
	p.TimeEnd = p.TimeEnd.Round(0)
	return p, nil
}

func needsDecode(p phos.Snapshot) bool {
	_, start := p.TimeStart.Zone()
	_, end := p.TimeEnd.Zone()
	if start%60 != 0 || end%60 != 0 || !utf8.ValidString(p.ID) || !utf8.ValidString(p.TraceID) ||
		!utf8.ValidString(p.ParentID) || !utf8.ValidString(p.Name) {
		return true
	}
	for _, a := range p.Attrs {
		switch a.Value.Kind() {
		case slog.KindString:
			if !utf8.ValidString(a.Value.String()) {
				return true
			}
		case slog.KindInt64, slog.KindUint64, slog.KindFloat64, slog.KindBool, slog.KindDuration:
		default:
			return true
		}
	}
	return false
}

// A correction to an old span must not debit a newer span's namespace.
// On the first write to a legacy cell, recover its counts as of the start
// of this transaction. Some rows may already have been replaced at seq.
func restoreNamespaces(ctx context.Context, tx *sql.Tx, k projection.Key, seq int64, counts map[string]int) error {
	rows, err := tx.QueryContext(ctx, `SELECT raw FROM dashboard_spans
		WHERE start >= $1 AND start < $2 AND service=$3 AND operation=$4
		AND lo < $5 AND (hi IS NULL OR hi >= $5)`, k.Start, k.Start+projection.Width, k.Service, k.Operation, seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return err
		}
		p, err := tracejsonl.Unmarshal(raw)
		if err != nil {
			return err
		}
		if ns := projection.Namespace(p); ns != "" {
			counts[ns]++
		}
	}
	return rows.Err()
}

func updateBucket(ctx context.Context, tx *sql.Tx, changed map[projection.Key]*projection.Cell, k projection.Key, p phos.Snapshot, sign int, seq int64) error {
	b := changed[k]
	if b == nil {
		b = &projection.Cell{}
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT raw FROM dashboard_buckets WHERE start=$1 AND service=$2 AND operation=$3 AND hi IS NULL`, k.Start, k.Service, k.Operation).Scan(&raw)
		if err == nil {
			if err = json.Unmarshal(raw, b); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if b.Namespaces == nil {
			b.Namespaces = make(map[string]int)
			if b.Counts.Spans > 0 {
				if err := restoreNamespaces(ctx, tx, k, seq, b.Namespaces); err != nil {
					return err
				}
			}
		}
		changed[k] = b
	}
	b.Apply(p, sign)
	return nil
}

func (s *Store) Ingest(ctx context.Context, batch storage.Batch) (storage.Revision, error) {
	s.writer.Lock()
	defer s.writer.Unlock()
	tx, err := s.begin(ctx)
	if err != nil {
		return storage.Revision{}, err
	}
	defer tx.Rollback()
	var r storage.Revision
	var origin string
	if err = tx.QueryRowContext(ctx, `SELECT epoch,seq,origin FROM dashboard_state WHERE id=1`).Scan(&r.Epoch, &r.MaxSeq, &origin); err != nil {
		return storage.Revision{}, err
	}
	source := batch.Source
	if source == "" && (len(batch.Spans) > 0 || batch.Checkpoint != nil || batch.Notice != "") {
		source = "phos"
	}
	if source != "" && origin != "" && origin != source {
		return storage.Revision{}, storage.ErrOrigin
	}
	cp := batch.Checkpoint
	if cp != nil {
		if cp.Name == "" || cp.Name == "updated_at" || strings.HasPrefix(cp.Name, seqPrefix) {
			return storage.Revision{}, fmt.Errorf("%w: invalid checkpoint name", storage.ErrInvalidBatch)
		}
		old, err := checkpoint(ctx, tx, cp.Name)
		if err != nil {
			return storage.Revision{}, err
		}
		if old.Sequence != 0 && cp.Sequence <= old.Sequence {
			return r, nil
		}
	}
	if (origin == "" && source != "") || batch.Notice != "" {
		if _, err = tx.ExecContext(ctx, `UPDATE dashboard_state SET origin=$1, notice=COALESCE(NULLIF($2,''),notice) WHERE id=1`, source, batch.Notice); err != nil {
			return storage.Revision{}, err
		}
	}
	changes := make([]cachedRow, 0)
	if len(batch.Spans) > 0 {
		changes, err = s.applySpans(ctx, tx, batch.Spans, r.MaxSeq+1)
		if err != nil {
			var limit *storage.TraceLimitError
			if errors.As(err, &limit) {
				ids, e := rejectedSpans(ctx, tx, batch.Spans, limit.TraceID, r.MaxSeq)
				if e != nil {
					return storage.Revision{}, e
				}
				limit.RejectedIDs = ids
			}
			return storage.Revision{}, err
		}
	}
	if cp != nil {
		if err = save(ctx, tx, cp.Name, cp.Value); err != nil {
			return storage.Revision{}, err
		}
		if cp.Sequence > 0 {
			if err = save(ctx, tx, seqPrefix+cp.Name, strconv.FormatUint(cp.Sequence, 10)); err != nil {
				return storage.Revision{}, err
			}
		}
	}
	if len(changes) > 0 {
		r.MaxSeq++
		if _, err = tx.ExecContext(ctx, `UPDATE dashboard_state SET seq=$1 WHERE id=1`, r.MaxSeq); err != nil {
			return storage.Revision{}, err
		}
		if err = save(ctx, tx, "updated_at", strconv.FormatInt(time.Now().UnixMilli(), 10)); err != nil {
			return storage.Revision{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return storage.Revision{}, err
	}
	if c := s.getCache(); c != nil {
		for _, row := range changes {
			c.Put(row.kind, row.key, r, row.raw)
		}
	}
	return r, nil
}

// Coalesce successive corrections before comparing against the current row.
// Replaying a batch with several versions of one span must also be a no-op.
func (s *Store) applySpans(ctx context.Context, tx *sql.Tx, spans []phos.Snapshot, seq int64) ([]cachedRow, error) {
	last := make(map[[2]string]int, len(spans))
	for i, p := range spans {
		if p.ID == "" {
			return nil, fmt.Errorf("%w: span ID is required", storage.ErrInvalidBatch)
		}
		last[[2]string{traceKey(p), p.ID}] = i
	}
	var changes []cachedRow
	// A nil entry marks a changed trace that needs its stored siblings.
	traces := make(map[string]*newTrace)
	buckets := map[projection.Key]*projection.Cell{}
	var lookup, insert *sql.Stmt
	if s.session == nil {
		var err error
		if len(last) > 1 {
			traces, err = newSQLiteTraces(ctx, tx, last)
			if err != nil {
				return nil, err
			}
		}
		lookup, err = tx.PrepareContext(ctx, `SELECT raw FROM dashboard_spans WHERE trace=$1 AND id=$2 AND hi IS NULL`)
		if err != nil {
			return nil, err
		}
		defer lookup.Close()
		insert, err = tx.PrepareContext(ctx, `INSERT INTO dashboard_spans(trace,id,lo,start,service,operation,raw) VALUES($1,$2,$3,$4,$5,$6,$7)`)
		if err != nil {
			return nil, err
		}
		defer insert.Close()
	}
	var pg postgresBatch
	for i, p := range spans {
		if s.session != nil && i%256 == 0 {
			if err := pg.load(ctx, tx, spans[i:min(i+256, len(spans))]); err != nil {
				return nil, err
			}
		}
		if last[[2]string{traceKey(p), p.ID}] != i {
			continue
		}
		raw, e := tracejsonl.Marshal(p)
		if e != nil {
			return nil, e
		}
		id := traceKey(p)
		if len(raw) > maxTraceBytes {
			return nil, &storage.TraceLimitError{TraceID: id}
		}
		old := pg.current[[2]string{id, p.ID}]
		fresh := traces[id]
		if fresh == nil && s.session == nil {
			e = lookup.QueryRowContext(ctx, id, p.ID).Scan(&old)
			if e != nil && !errors.Is(e, sql.ErrNoRows) {
				return nil, e
			}
		}
		if bytes.Equal(old, raw) {
			continue
		}
		span, e := projectionSpan(p, raw)
		if e != nil {
			return nil, e
		}
		if fresh != nil {
			if e = fresh.add(span, raw); e != nil {
				return nil, &storage.TraceLimitError{TraceID: id}
			}
		}
		if old != nil {
			previous, e := tracejsonl.Unmarshal(old)
			if e != nil {
				return nil, e
			}
			// Older rows may have been indexed under unresolved names. Debit the
			// bucket that was credited, even if the snapshot has different names.
			var prior projection.Key
			var start int64
			e = tx.QueryRowContext(ctx, `UPDATE dashboard_spans SET hi=$1 WHERE trace=$2 AND id=$3 AND hi IS NULL
				RETURNING start,service,operation`, seq, id, p.ID).Scan(&start, &prior.Service, &prior.Operation)
			if e != nil {
				return nil, e
			}
			prior.Start = projection.BucketStart(start)
			if e = updateBucket(ctx, tx, buckets, prior, previous, -1, seq); e != nil {
				return nil, e
			}
		}
		key := projection.KeyFor(span)
		if s.session != nil {
			pg.add(id, p.ID, span.TimeStart.UnixMilli(), key.Service, key.Operation, raw)
			if len(pg.raw) >= 256 || pg.size >= maxTraceBytes {
				if e = pg.flush(ctx, tx, seq); e != nil {
					return nil, e
				}
			}
		} else if _, e = insert.ExecContext(ctx, id, p.ID, seq, span.TimeStart.UnixMilli(), key.Service, key.Operation, raw); e != nil {
			return nil, e
		}
		if e = updateBucket(ctx, tx, buckets, key, span, 1, seq); e != nil {
			return nil, e
		}
		if _, known := traces[id]; !known {
			traces[id] = nil
		}
	}
	if err := pg.flush(ctx, tx, seq); err != nil {
		return nil, err
	}
	for id, fresh := range traces {
		var members []phos.Snapshot
		if fresh != nil {
			members = fresh.spans
		} else {
			var err error
			members, err = readStoredTrace(ctx, tx, id, seq)
			if err != nil {
				if errors.Is(err, storage.ErrLimit) {
					return nil, &storage.TraceLimitError{TraceID: id}
				}
				return nil, err
			}
		}
		raw, e := json.Marshal(projection.Summarize(members))
		if e != nil {
			return nil, e
		}
		changes = append(changes, cachedRow{"trace", id, raw})
		if _, e = tx.ExecContext(ctx, `UPDATE dashboard_traces SET hi=$1 WHERE trace=$2 AND hi IS NULL`, seq, id); e != nil {
			return nil, e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO dashboard_traces VALUES($1,$2,NULL,$3)`, id, seq, raw); e != nil {
			return nil, e
		}
	}
	for k, b := range buckets {
		raw, e := json.Marshal(b)
		if e != nil {
			return nil, e
		}
		changes = append(changes, cachedRow{"bucket", cellKey(k), raw})
		if _, e = tx.ExecContext(ctx, `UPDATE dashboard_buckets SET hi=$1 WHERE start=$2 AND service=$3 AND operation=$4 AND hi IS NULL`, seq, k.Start, k.Service, k.Operation); e != nil {
			return nil, e
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO dashboard_buckets VALUES($1,$2,$3,$4,NULL,$5)`, k.Start, k.Service, k.Operation, seq, raw); e != nil {
			return nil, e
		}
	}

	return changes, nil
}
