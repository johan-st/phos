package sqlstore

import (
	"context"
	"database/sql"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
)

// Only the failure path needs this query. The transaction may already have
// staged inserts and corrections, so measure the last committed revision.
func rejectedSpans(ctx context.Context, tx *sql.Tx, spans []phos.Snapshot, trace string, seq int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,length(raw) FROM dashboard_spans
		WHERE trace=$1 AND lo<=$2 AND (hi IS NULL OR hi>$2)`, trace, seq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sizes := make(map[string]int)
	total := 0
	for rows.Next() {
		var id string
		var size int
		if err = rows.Scan(&id, &size); err != nil {
			return nil, err
		}
		sizes[id] = size
		total += size
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}

	// Match applySpans' last-write-wins rule. Apply shrinking corrections
	// first, then reserve space for other corrections before admitting new IDs.
	last := make(map[string]int)
	for i, span := range spans {
		if traceKey(span) == trace {
			last[span.ID] = i
		}
	}
	type change struct {
		id    string
		bytes int
	}
	var corrections, additions []change
	for i, span := range spans {
		if traceKey(span) != trace || last[span.ID] != i {
			continue
		}
		raw, err := tracejsonl.Marshal(span)
		if err != nil {
			return nil, err
		}
		old, exists := sizes[span.ID]
		delta := len(raw) - old
		switch {
		case !exists:
			additions = append(additions, change{span.ID, delta})
		case delta > 0:
			corrections = append(corrections, change{span.ID, delta})
		default:
			total += delta
		}
	}
	count := len(sizes)
	var rejected []string
	for _, c := range append(corrections, additions...) {
		_, exists := sizes[c.id]
		if (!exists && count >= maxTraceSpans) || total+c.bytes > maxTraceBytes {
			rejected = append(rejected, c.id)
			continue
		}
		if !exists {
			count++
		}
		total += c.bytes
	}
	return rejected, nil
}
