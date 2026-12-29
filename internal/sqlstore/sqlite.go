package sqlstore

import (
	"context"
	"database/sql"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

type newTrace struct {
	spans []phos.Snapshot
	bytes int
}

// Probe the current-span index before inserting anything. Only a trace with
// no stored siblings can be summarized from this batch alone. The keys in
// last already account for multiple versions of one span in the same batch.
func newSQLiteTraces(ctx context.Context, tx *sql.Tx, last map[[2]string]int) (map[string]*newTrace, error) {
	counts := make(map[string]int)
	for key := range last {
		counts[key[0]]++
	}
	exists, err := tx.PrepareContext(ctx, `SELECT EXISTS(SELECT 1 FROM dashboard_spans WHERE trace=$1 AND hi IS NULL)`)
	if err != nil {
		return nil, err
	}
	defer exists.Close()
	fresh := make(map[string]*newTrace, len(counts))
	for id, count := range counts {
		if count > maxTraceSpans {
			return nil, &storage.TraceLimitError{TraceID: id}
		}
		var stored bool
		if err := exists.QueryRowContext(ctx, id).Scan(&stored); err != nil {
			return nil, err
		}
		if !stored {
			fresh[id] = &newTrace{spans: make([]phos.Snapshot, 0, count)}
		}
	}
	return fresh, nil
}

func (t *newTrace) add(p phos.Snapshot, raw []byte) error {
	t.bytes += len(raw)
	if t.bytes > maxTraceBytes {
		return storage.ErrLimit
	}
	t.spans = append(t.spans, p)
	return nil
}
