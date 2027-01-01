package dashboard

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"

	"github.com/johan-st/phos/internal/projection"
	_ "modernc.org/sqlite"
)

type archiveSource interface {
	querySource
	runQuery(context.Context, *searchJob)
}

// Results are disposable, disk-backed and isolated from the ingestion writer.
// Ordinal cursors page a frozen sorted result with indexed seeks, not OFFSET scans.
type storedResults struct {
	db    *sql.DB
	tx    *sql.Tx
	path  string
	count int
}

func newStoredResults(ctx context.Context, dir string) (*storedResults, error) {
	f, err := os.CreateTemp(dir, "query-*.db")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		os.Remove(path)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	r := &storedResults{db: db, path: path}
	_, err = db.ExecContext(ctx, `PRAGMA journal_mode=OFF; CREATE TABLE matches(trace TEXT PRIMARY KEY,sort REAL NOT NULL,raw BLOB NOT NULL);CREATE TABLE facets(kind TEXT,namespace TEXT,value TEXT,n INTEGER,PRIMARY KEY(kind,namespace,value));CREATE TABLE pages(ordinal INTEGER PRIMARY KEY,raw BLOB NOT NULL)`)
	if err == nil {
		r.tx, err = db.BeginTx(ctx, nil)
	}
	if err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}
func (r *storedResults) close() {
	if r.tx != nil {
		r.tx.Rollback()
	}
	r.db.Close()
	os.Remove(r.path)
}
func (r *storedResults) add(ctx context.Context, t traceSummary, sort string) error {
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	key := projection.SortValue(t, sort)
	_, err = r.tx.ExecContext(ctx, `INSERT INTO matches VALUES(?,?,?)`, t.TraceID, key, raw)
	if err == nil {
		r.count++
	}
	return err
}
func (r *storedResults) facets(ctx context.Context, namespace, svc, op string, n int) error {
	if n == 0 {
		return nil
	}
	// Empty labels contribute to Other without copying oversized values into the spool.
	if !projection.FacetLabelOK(namespace, svc) {
		namespace, svc = "", ""
	}
	if !projection.FacetLabelOK("", op) {
		op = ""
	}
	const insert = `INSERT INTO facets VALUES(?,?,?,?) ON CONFLICT(kind,namespace,value) DO UPDATE SET n=n+excluded.n`
	if _, err := r.tx.ExecContext(ctx, insert, "service", namespace, svc, n); err != nil {
		return err
	}
	_, err := r.tx.ExecContext(ctx, insert, "operation", "", op, n)
	return err
}
func (r *storedResults) finish(ctx context.Context) error {
	if _, err := r.tx.ExecContext(ctx, `INSERT INTO pages SELECT row_number() OVER(ORDER BY sort DESC,trace DESC),raw FROM matches`); err != nil {
		return err
	}
	return r.tx.Commit()
}
func (r *storedResults) page(ctx context.Context, offset int) ([]traceSummary, error) {
	out := []traceSummary{}
	rows, err := r.db.QueryContext(ctx, `SELECT raw FROM pages WHERE ordinal>? ORDER BY ordinal LIMIT ?`, offset, searchPageSize)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var t traceSummary
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (r *storedResults) facet(ctx context.Context, kind string) (searchFacet, error) {
	out := searchFacet{Values: []facetValue{}}
	rows, err := r.db.QueryContext(ctx, `SELECT namespace,value,n FROM facets WHERE kind=? ORDER BY n DESC,namespace,value`, kind)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var v facetValue
		if err = rows.Scan(&v.ServiceNamespace, &v.Value, &v.Count); err != nil {
			return out, err
		}
		if v.Value == "" || len(out.Values) >= 8 {
			out.Other += v.Count
		} else {
			out.Values = append(out.Values, v)
		}
	}
	return out, rows.Err()
}
func (s *dashboardStore) runQuery(ctx context.Context, j *searchJob) {
	w, err := s.Stamp(ctx)
	j.mu.Lock()
	j.stamp = w
	j.mu.Unlock()
	var r *storedResults
	if err == nil {
		r, err = newStoredResults(ctx, s.resultsDir)
	}
	scanned := 0
	var agg searchAggregates
	if err == nil {
		agg, err = projection.Scan(ctx, s.backend, j.query, w, projection.Output{
			Summary: func(t traceSummary) error {
				scanned++
				if scanned%1000 == 0 {
					j.mu.Lock()
					j.coverage.Scanned = scanned
					j.seq++
					j.mu.Unlock()
				}
				return r.add(ctx, t, j.query.Sort)
			},
			Facets: func(ns, svc, op string, n int) error { return r.facets(ctx, ns, svc, op, n) },
		})
		s.backendStatus(err)
	}
	if err == nil {
		err = r.finish(ctx)
	}
	if err == nil {
		agg.Services, err = r.facet(ctx, "service")
	}
	if err == nil {
		agg.Operations, err = r.facet(ctx, "operation")
	}
	if err == nil {
		err = ctx.Err()
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.disposed {
		if r != nil {
			r.close()
		}
		return
	}
	j.coverage.Running = false
	j.coverage.Scanned = scanned
	j.coverage.Complete = err == nil
	j.seq++
	if err != nil {
		j.coverage.Reason = fmt.Sprintf("Local query incomplete: %v", err)
		// Failed materialisation has no consistent page/aggregate population.
		if r != nil {
			r.close()
		}
		return
	}
	j.result = r
	j.aggregates = agg
	for _, v := range agg.Services.Values {
		j.services[v.Value] = true
	}
	for _, v := range agg.Operations.Values {
		j.operations[v.Value] = true
	}
}

func (j *searchJob) dispose() {
	j.cancel()
	j.mu.Lock()
	defer j.mu.Unlock()
	j.disposed = true
	if j.result != nil {
		j.result.close()
		j.result = nil
	}
}
