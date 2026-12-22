// Package benchtrace supplies the same input to the storage and dashboard benchmarks.
package benchtrace

import (
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

const TraceSize = 16

func CheckArchive(t testing.TB, db storage.Store, want int) {
	t.Helper()
	ctx := t.Context()
	rev, err := db.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rollups, ok := db.(storage.Aggregator)
	if !ok {
		t.Fatal("archive does not support buckets")
	}
	buckets, err := rollups.Buckets(ctx, storage.Query{}, rev)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, bucket := range buckets {
		count += bucket.Spans
	}
	if count != want {
		t.Fatalf("stored %d spans, want %d", count, want)
	}
}

// Spans returns reproducible complete traces without inserting keys in sorted order.
func Spans(firstTrace, count int) []phos.Snapshot {
	base := time.Unix(1_730_000_000, 0).UTC()
	names := [...]string{"api:checkout", "catalog:lookup", "db:select", "billing:quote"}
	out := make([]phos.Snapshot, 0, count*TraceSize)
	for n := firstTrace; n < firstTrace+count; n++ {
		rng := rand.NewPCG(uint64(n), 42)
		id := fmt.Sprintf("%016x%016x", rng.Uint64(), rng.Uint64())
		var root string
		start := base.Add(time.Duration(n) * 10 * time.Millisecond)
		for i := range TraceSize {
			at := start.Add(time.Duration(i) * time.Millisecond)
			s := phos.Snapshot{
				TraceID: id, ID: fmt.Sprintf("%016x", rng.Uint64()), ParentID: root,
				Name: names[i%len(names)], Kind: phos.Client,
				TimeStart: at, TimeEnd: at.Add(time.Duration(1+(n+i)%9) * time.Millisecond),
				Attrs: []slog.Attr{slog.String("region", "eu-west"), slog.Int("shard", n%32)},
			}
			if i == 0 {
				root = s.ID
				s.Kind, s.TimeEnd = phos.Server, at.Add(30*time.Millisecond)
				s.Events = []phos.SnapshotEvent{{Time: at.Add(time.Millisecond), Name: "authenticated"}}
			}
			if i == 3 && n%20 == 0 {
				s.Failed = true
				s.Errors = []phos.SnapshotError{{Err: errors.New("timeout")}}
			}
			out = append(out, s)
		}
	}
	return out
}

// Writes times one acknowledged batch at a time, including the store's encoding.
func Writes(b *testing.B, size int, write func([]phos.Snapshot) error) {
	b.Helper()
	b.ReportAllocs()
	var spans []phos.Snapshot
	var latencies []time.Duration
	next := 0
	for b.Loop() {
		if len(spans) < size {
			b.StopTimer()
			spans = Spans(next, 256)
			next += 256
			b.StartTimer()
		}
		// Elapsed uses the high-resolution benchmark clock on Windows.
		start := b.Elapsed()
		if err := write(spans[:size]); err != nil {
			b.Fatal(err)
		}
		latencies = append(latencies, b.Elapsed()-start)
		spans = spans[size:]
	}
	slices.Sort(latencies)
	b.ReportMetric(float64(b.N*size)/b.Elapsed().Seconds(), "spans/s")
	for _, p := range []int{50, 95} {
		b.ReportMetric(float64(latencies[(b.N*p-1)/100])/1e3, fmt.Sprintf("p%d-us", p))
	}
}
