package storage

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/benchtrace"
	"github.com/johan-st/phos/internal/tracejsonl"
)

var backends = []struct {
	name string
	open func(testing.TB, bool) backend
}{
	{"SQLite", openSQLite},
	{"JetStream", openNATS},
}

// Each event is a batch of Phos JSON lines. When indexing complete traces,
// reuse slices of those same bytes for the latest snapshot of each trace.
func encode(spans []phos.Snapshot, index bool) ([]byte, []snapshot, error) {
	data := make([]byte, 0, len(spans)*512)
	var traces []snapshot
	start := 0
	for i, span := range spans {
		line, err := tracejsonl.Marshal(span)
		if err != nil {
			return nil, nil, err
		}
		data = append(data, line...)
		data = append(data, '\n')
		if index && (i+1 == len(spans) || spans[i+1].TraceID != span.TraceID) {
			traces = append(traces, snapshot{span.TraceID, data[start:]})
			start = len(data)
		}
	}
	return data, traces, nil
}

func checkBatches(t testing.TB, store backend, want int) {
	t.Helper()
	got, err := store.batches(t.Context())
	if err != nil || got != uint64(want) {
		t.Fatalf("stored %d batches, want %d, err=%v", got, want, err)
	}
}

func checkTraces(t testing.TB, store backend, traces []snapshot) {
	t.Helper()
	for _, snap := range traces {
		got, err := store.lookup(t.Context(), snap.id)
		if err != nil || !bytes.Equal(got, snap.data) {
			t.Fatalf("snapshot %s mismatch, err=%v", snap.id, err)
		}
	}
}

func TestStorage(t *testing.T) {
	for _, impl := range backends {
		t.Run(impl.name, func(t *testing.T) {
			store := impl.open(t, true)
			spans := benchtrace.Spans(0, 2)
			for version := range 2 {
				spans[0].Failed = version == 1
				data, traces, err := encode(spans, true)
				if err != nil || len(traces) != 2 || !bytes.Equal(bytes.Join([][]byte{traces[0].data, traces[1].data}, nil), data) {
					t.Fatalf("invalid encoded traces, err=%v", err)
				}
				if err := store.write(t.Context(), data, traces); err != nil {
					t.Fatal(err)
				}
				checkBatches(t, store, version+1)
				checkTraces(t, store, traces)
			}
		})
	}
}

func BenchmarkWrite(b *testing.B) {
	for _, tc := range []struct {
		name  string
		size  int
		index bool
	}{
		{"Append", 1, false},
		{"Append", benchtrace.TraceSize, false},
		{"Append", 256, false},
		{"AppendAndSnapshot", benchtrace.TraceSize, true},
		{"AppendAndSnapshot", 256, true},
	} {
		for _, mode := range []string{"Sync", "Buffered"} {
			for _, impl := range backends {
				name := fmt.Sprintf("%s/spans=%d/%s/%s", tc.name, tc.size, mode, impl.name)
				b.Run(name, func(b *testing.B) {
					store := impl.open(b, mode == "Sync")
					ctx := b.Context()
					var last []snapshot
					benchtrace.Writes(b, tc.size, func(spans []phos.Snapshot) error {
						data, traces, err := encode(spans, tc.index)
						if err != nil {
							return err
						}
						last = traces
						return store.write(ctx, data, traces)
					})
					checkBatches(b, store, b.N)
					checkTraces(b, store, last)
				})
			}
		}
	}
}

func BenchmarkReadTrace(b *testing.B) {
	for _, impl := range backends {
		b.Run(impl.name, func(b *testing.B) {
			store := impl.open(b, true)
			ctx := b.Context()
			var traces []snapshot
			for i := 0; i < 512; i += 16 {
				data, batch, err := encode(benchtrace.Spans(i, 16), true)
				if err != nil {
					b.Fatal(err)
				}
				if err := store.write(ctx, data, batch); err != nil {
					b.Fatal(err)
				}
				traces = append(traces, batch...)
			}
			checkTraces(b, store, traces)
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				i = (i + 193) % len(traces)
				data, err := store.lookup(ctx, traces[i].id)
				if err != nil || len(data) != len(traces[i].data) {
					b.Fatalf("read trace %d, err=%v", i, err)
				}
			}
		})
	}
}
