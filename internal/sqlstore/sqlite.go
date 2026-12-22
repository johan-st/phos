package sqlstore

import (
	"context"
	"database/sql"
	"log/slog"
	"unicode/utf8"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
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
			return nil, storage.ErrLimit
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
	// Match the persisted JSON representation, including its wall-clock
	// timestamps. Resolve unusual attributes from the bytes already encoded.
	if needsDecode(p) {
		var err error
		p, err = tracejsonl.Unmarshal(raw)
		if err != nil {
			return err
		}
	} else {
		p.TimeStart = p.TimeStart.Round(0)
		p.TimeEnd = p.TimeEnd.Round(0)
	}
	t.spans = append(t.spans, p)
	return nil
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
