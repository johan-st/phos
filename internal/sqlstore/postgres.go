package sqlstore

import (
	"context"
	"database/sql"

	"github.com/johan-st/phos"
)

// Transfer entire batches across the network. The projection and correction
// logic is shared with SQLite, which can do local point reads cheaply.
type postgresBatch struct {
	current                       map[[2]string][]byte
	trace, id, service, operation []string
	start                         []int64
	raw                           [][]byte
	size                          int
}

func (b *postgresBatch) load(ctx context.Context, tx *sql.Tx, spans []phos.Snapshot) error {
	traces, ids := make([]string, len(spans)), make([]string, len(spans))
	for i, p := range spans {
		traces[i], ids[i] = traceKey(p), p.ID
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT s.trace,s.id,s.raw FROM unnest($1::text[],$2::text[]) AS incoming(trace,id)
		JOIN dashboard_spans s ON s.trace=incoming.trace AND s.id=incoming.id WHERE s.hi IS NULL`, traces, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	b.current = make(map[[2]string][]byte)
	for rows.Next() {
		var key [2]string
		var raw []byte
		if err = rows.Scan(&key[0], &key[1], &raw); err != nil {
			return err
		}
		b.current[key] = raw
	}
	return rows.Err()
}

func (b *postgresBatch) add(trace, id string, start int64, service, operation string, raw []byte) {
	b.trace = append(b.trace, trace)
	b.id = append(b.id, id)
	b.start = append(b.start, start)
	b.service = append(b.service, service)
	b.operation = append(b.operation, operation)
	b.raw = append(b.raw, raw)
	b.size += len(raw)
}

func (b *postgresBatch) flush(ctx context.Context, tx *sql.Tx, seq int64) error {
	if len(b.raw) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO dashboard_spans(trace,id,lo,start,service,operation,raw)
		SELECT trace,id,$1,start_ms,service,operation,raw FROM
		unnest($2::text[],$3::text[],$4::bigint[],$5::text[],$6::text[],$7::bytea[])
		AS incoming(trace,id,start_ms,service,operation,raw)`, seq, b.trace, b.id, b.start, b.service, b.operation, b.raw)
	*b = postgresBatch{current: b.current}
	return err
}
