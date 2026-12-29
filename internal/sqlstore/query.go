package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
)

const (
	maxTraceBytes = 50 * 1024 * 1024
	maxTraceSpans = 25_000
)

func traceKey(p phos.Snapshot) string {
	if p.TraceID != "" {
		return p.TraceID
	}
	return p.ID
}

func readStoredTrace(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, id string, seq int64) (out []phos.Snapshot, err error) {
	rows, err := db.QueryContext(ctx, `SELECT raw FROM dashboard_spans WHERE trace=$1 AND lo<=$2 AND (hi IS NULL OR hi>$3) ORDER BY id`, id, seq, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		size += len(raw)
		if size > maxTraceBytes || len(out) >= maxTraceSpans {
			return out, storage.ErrLimit
		}
		p, e := tracejsonl.Unmarshal(raw)
		if e != nil {
			return nil, e
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) Trace(ctx context.Context, id string, w storage.Revision) ([]phos.Snapshot, error) {
	if err := s.validate(ctx, w); err != nil {
		return nil, err
	}
	return readStoredTrace(ctx, s.db, id, w.MaxSeq)
}

func (s *Store) Services(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT service FROM dashboard_spans WHERE hi IS NULL ORDER BY service LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// Visit retrieves each candidate trace once including siblings outside the window.
// Windowed keyset reads release the rows before entering a caller's callback.
func (s *Store) Visit(ctx context.Context, q storage.Query, r storage.Revision, yield func([]phos.Snapshot) error) error {
	if err := s.validate(ctx, r); err != nil {
		return err
	}
	last := ""
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT trace FROM dashboard_spans
    WHERE start >= $1 AND start < $2 AND lo <= $3 AND (hi IS NULL OR hi > $3)
    AND ($4='' OR trace=$4) AND trace > $5 ORDER BY trace LIMIT 256`, q.From, q.To, r.MaxSeq, q.TraceID, last)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			if err = rows.Scan(&last); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, last)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			spans, err := readStoredTrace(ctx, s.db, id, r.MaxSeq)
			if err != nil {
				return err
			}
			if err = yield(spans); err != nil {
				return err
			}
		}
		if len(ids) < 256 {
			return nil
		}
	}
}

// Older archives subtracted the start from a missing end timestamp.
// Normalize those rows on read without rewriting any historical revisions.
func decodeSummary(raw []byte, t *storage.Summary) error {
	if err := json.Unmarshal(raw, t); err != nil {
		return err
	}
	if t.Duration < 0 {
		t.UnknownDuration = true
		t.Duration = 0
	}
	return nil
}

// Summaries uses the persisted summaries for filters covered by the time index.
// Keep case folding in Go for identical Unicode matching across drivers.
func (s *Store) Summaries(ctx context.Context, q storage.Query, r storage.Revision, emit func(storage.Summary) error) error {
	if err := s.validate(ctx, r); err != nil {
		return err
	}
	if q.TraceID != "" && q.Service == "" && q.Operation == "" {
		if t, ok := s.CachedSummary(ctx, q.TraceID, r); ok {
			var present int
			err := s.db.QueryRowContext(ctx, `SELECT 1 FROM dashboard_spans WHERE trace=$1 AND start>=$2 AND start<$3 AND lo<=$4 AND (hi IS NULL OR hi>$4) LIMIT 1`, q.TraceID, q.From, q.To, r.MaxSeq).Scan(&present)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			return emit(t)
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.raw,c.service FROM dashboard_traces t JOIN
   (SELECT DISTINCT trace, CASE WHEN $1='' THEN '' ELSE service END AS service FROM dashboard_spans
    WHERE start >= $2 AND start < $3 AND lo <= $4 AND (hi IS NULL OR hi > $4)
    AND ($5='' OR operation=$5) AND ($6='' OR trace=$6)) c ON t.trace=c.trace
    WHERE t.lo <= $4 AND (t.hi IS NULL OR t.hi > $4) ORDER BY t.trace`,
		q.Service, q.From, q.To, r.MaxSeq, q.Operation, q.TraceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	last := ""
	for rows.Next() {
		var raw []byte
		var svc string
		if err = rows.Scan(&raw, &svc); err != nil {
			return err
		}
		if q.Service != "" && !strings.EqualFold(q.Service, svc) {
			continue
		}
		var t storage.Summary
		if err = decodeSummary(raw, &t); err != nil {
			return err
		}
		if t.TraceID == last {
			continue
		}
		last = t.TraceID
		if err = emit(t); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Cells reads complete seconds from projections and clipped edges from raw spans.
func (s *Store) Cells(ctx context.Context, q storage.Query, r storage.Revision, from, to int64, whole bool, emit func(projection.Key, projection.Cell) error) error {
	if from >= to {
		return nil
	}
	if whole && q.Service != "" && q.Operation != "" && to-from == projection.Width {
		// A service filter is case-insensitive. Resolve matching keys before consulting KV.
		if cache := s.getCache(); cache != nil {
			return s.cachedCells(ctx, cache, q, r, from, emit)
		}
	}
	table := "dashboard_spans"
	if whole {
		table = "dashboard_buckets"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT start,service,operation,raw FROM `+table+`
  WHERE start >= $1 AND start < $2 AND lo <= $3 AND (hi IS NULL OR hi > $3)
    AND ($4='' OR operation=$4) ORDER BY start,service,operation`, from, to, r.MaxSeq, q.Operation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key projection.Key
		var raw []byte
		if err = rows.Scan(&key.Start, &key.Service, &key.Operation, &raw); err != nil {
			return err
		}
		if q.Service != "" && !strings.EqualFold(key.Service, q.Service) {
			continue
		}
		var b projection.Cell
		if whole {
			if err = json.Unmarshal(raw, &b); err != nil {
				return err
			}
		} else {
			p, e := tracejsonl.Unmarshal(raw)
			if e != nil {
				return e
			}
			b.Apply(p, 1)
		}
		if err = emit(key, b); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) cachedCells(ctx context.Context, cache projection.Cache, q storage.Query, r storage.Revision, from int64, emit func(projection.Key, projection.Cell) error) error {
	rows, err := s.db.QueryContext(ctx, `SELECT service,lo FROM dashboard_buckets WHERE start=$1 AND operation=$2 AND lo<=$3 AND (hi IS NULL OR hi>$3)`, from, q.Operation, r.MaxSeq)
	if err != nil {
		return err
	}
	defer rows.Close()
	type cellVersion struct {
		service string
		lo      int64
	}
	var versions []cellVersion
	for rows.Next() {
		var v cellVersion
		if err = rows.Scan(&v.service, &v.lo); err != nil {
			return err
		}
		if strings.EqualFold(v.service, q.Service) {
			versions = append(versions, v)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, v := range versions {
		k := projection.Key{Start: from, Service: v.service, Operation: q.Operation}
		rev := storage.Revision{Epoch: r.Epoch, MaxSeq: v.lo}
		var b projection.Cell
		raw := cache.Get(ctx, "bucket", cellKey(k), rev)
		if len(raw) == 0 || json.Unmarshal(raw, &b) != nil {
			if err = s.db.QueryRowContext(ctx, `SELECT raw FROM dashboard_buckets WHERE start=$1 AND service=$2 AND operation=$3 AND lo=$4`, k.Start, k.Service, k.Operation, v.lo).Scan(&raw); err != nil {
				return err
			}
			b = projection.Cell{}
			if err = json.Unmarshal(raw, &b); err != nil {
				return err
			}
		}
		if err = emit(k, b); err != nil {
			return err
		}
	}
	return nil
}

func normalizeRange(q storage.Query) storage.Query {
	if q.To == 0 {
		if q.Window > 0 {
			q.To = time.Now().UnixMilli()
			q.From = q.To - q.Window
		} else {
			q.To = projection.MaxQueryTime
		}
	}
	return q
}

func (s *Store) Search(ctx context.Context, q storage.Query, r storage.Revision) (storage.Page, error) {
	if q.Offset < 0 || q.Limit < 0 {
		return storage.Page{}, errors.New("invalid pagination")
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	q = normalizeRange(q)
	if err := projection.Validate(q); err != nil {
		return storage.Page{}, err
	}
	var page storage.Page
	// Sort only a bounded prefix. Dashboard queries instead stream into a temporary result file.
	less := func(i, j int) bool {
		a, b := page.Summaries[i], page.Summaries[j]
		x, y := projection.SortValue(a, q.Sort), projection.SortValue(b, q.Sort)
		return x > y || (x == y && a.TraceID > b.TraceID)
	}
	end := q.Offset + q.Limit
	if end < 0 {
		return page, errors.New("invalid pagination")
	}
	emit := func(t storage.Summary) error {
		page.Total++
		page.Summaries = append(page.Summaries, t)
		if len(page.Summaries) > end && len(page.Summaries)-end >= 1024 {
			sort.Slice(page.Summaries, less)
			page.Summaries = page.Summaries[:end]
		}
		return nil
	}
	var err error
	if projection.BucketCompatible(q) || (q.TraceID != "" && q.Text == "" && len(q.Attributes) == 0) {
		err = s.Summaries(ctx, q, r, func(t storage.Summary) error {
			if projection.SummaryMatches(t, q) {
				return emit(t)
			}
			return nil
		})
	} else {
		err = s.Visit(ctx, q, r, func(spans []phos.Snapshot) error {
			t := projection.Summarize(spans)
			if projection.SummaryMatches(t, q) {
				for _, p := range spans {
					if projection.MatchSpan(p, q) {
						return emit(t)
					}
				}
			}
			return nil
		})
	}
	if err != nil {
		return storage.Page{}, err
	}
	sort.Slice(page.Summaries, less)
	page.Summaries = page.Summaries[min(q.Offset, page.Total):min(end, page.Total)]
	return page, nil
}

func (s *Store) Buckets(ctx context.Context, q storage.Query, r storage.Revision) ([]storage.Bucket, error) {
	q = normalizeRange(q)
	agg, err := projection.Scan(ctx, s, q, r, projection.Output{})
	return agg.Buckets, err
}
