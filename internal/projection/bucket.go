package projection

import (
	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

const Width int64 = 1000

type Key struct {
	Start              int64
	Service, Operation string
}

func BucketStart(ms int64) int64 { return ms / Width * Width }

func KeyFor(p phos.Snapshot) Key {
	svc, op := SpanNames(p)
	return Key{BucketStart(p.TimeStart.UnixMilli()), svc, op}
}

// Cell is the persisted, additive one-second projection. Store counts, so
// corrections can subtract the old contribution before adding its replacement.
type Cell struct {
	Counts    storage.Bucket
	Histogram map[int64]int64
	// A persisted empty map distinguishes unqualified services from legacy
	// cells that have never had their namespace counts computed.
	Namespaces map[string]int
}

func (b *Cell) Apply(p phos.Snapshot, sign int) {
	if b.Histogram == nil {
		b.Histogram = make(map[int64]int64)
	}
	var delta storage.Bucket
	AddSpan(&delta, p)
	b.Counts.Spans += sign * delta.Spans
	b.Counts.Errors += sign * delta.Errors
	b.Counts.UnknownDuration += sign * delta.UnknownDuration
	if ns := Namespace(p); ns != "" {
		if b.Namespaces == nil {
			b.Namespaces = make(map[string]int)
		}
		b.Namespaces[ns] += sign
		if b.Namespaces[ns] <= 0 {
			delete(b.Namespaces, ns)
		}
	}
	for i, n := range delta.DurationCounts {
		b.Counts.DurationCounts[i] += sign * n
	}
	if delta.UnknownDuration == 0 {
		v := HistogramValue(p)
		b.Histogram[v] += int64(sign)
		if b.Histogram[v] == 0 {
			delete(b.Histogram, v)
		}
	}
}
