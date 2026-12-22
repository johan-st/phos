package storage

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// Return the same ordered JSON lines for a dense range of consecutive seconds.
func (s *sqliteStore) window(ctx context.Context, keys []string) ([]byte, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT payload FROM snapshots WHERE id BETWEEN ? AND ? ORDER BY id", keys[0], keys[len(keys)-1])
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []byte
	for rows.Next() {
		var line sql.RawBytes
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		out = append(out, line...)
	}
	return out, rows.Err()
}

func (s *natsStore) window(ctx context.Context, keys []string) ([]byte, error) {
	var out []byte
	for _, k := range keys {
		line, err := s.lookup(ctx, k)
		if err != nil {
			return nil, err
		}
		out = append(out, line...)
	}
	return out, nil
}

func BenchmarkReadMinute(b *testing.B) {
	for _, impl := range backends {
		b.Run(impl.name, func(b *testing.B) {
			store := impl.open(b, true)
			ctx := b.Context()
			const minutes = 16
			var keys [minutes][]string
			var packed [minutes]snapshot
			for m := range minutes {
				var seconds []snapshot
				var data []byte
				for s := range 60 {
					ts := 1_730_000_040 + m*60 + s
					key := fmt.Sprintf("second.%d", ts)
					line := fmt.Appendf(nil, `{"start":%d,"spans":25,"errors":%d,"duration_counts":[1,2,3,7,5,4,0,1,1,0,0,1,0,0,0,0,0,0,0,0]}`+"\n", ts, s%3)
					seconds = append(seconds, snapshot{key, line})
					keys[m] = append(keys[m], key)
					data = append(data, line...)
				}
				packed[m] = snapshot{fmt.Sprintf("minute.%d", m), data}
				if err := store.write(ctx, data, append(seconds, packed[m])); err != nil {
					b.Fatal(err)
				}
				if got, err := store.window(ctx, keys[m]); err != nil || !bytes.Equal(got, data) {
					b.Fatalf("second buckets mismatch, err=%v", err)
				}
			}
			checkTraces(b, store, packed[:])
			for _, layout := range []string{"Seconds", "Packed"} {
				b.Run(layout, func(b *testing.B) {
					b.ReportAllocs()
					i := 0
					for b.Loop() {
						var data []byte
						var err error
						if layout == "Seconds" {
							data, err = store.window(ctx, keys[i])
						} else {
							data, err = store.lookup(ctx, packed[i].id)
						}
						if err != nil || len(data) != len(packed[i].data) {
							b.Fatalf("read minute %d, err=%v", i, err)
						}
						i = (i + 1) % minutes
					}
				})
			}
		})
	}
}
