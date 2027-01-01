package projection

import (
	"math/bits"
	"sort"
	"time"

	hdr "github.com/HdrHistogram/hdrhistogram-go"
	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

// Versioned, additive span statistics. Duration bins are (previous, upper],
// except the first includes zero and the last is unbounded. Unknown durations
// are counted separately, never presented as zero-latency observations.
var DurationBounds = [storage.DurationBinCount]float64{0.1, 0.2, 0.5, 1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000, 60000, 300000, 0}

func AddSpan(b *storage.Bucket, p phos.Snapshot) {
	b.Spans++
	if Failed(p) {
		b.Errors++
	}
	if p.TimeEnd.IsZero() || p.TimeEnd.Before(p.TimeStart) {
		b.UnknownDuration++
		return
	}
	duration := float64(p.TimeEnd.Sub(p.TimeStart)) / float64(time.Millisecond)
	for i, bound := range DurationBounds {
		if bound == 0 || duration <= bound {
			b.DurationCounts[i]++
			return
		}
	}
}

// UTC epoch alignment makes full buckets reusable across neighboring queries.
// Only edge buckets are clipped to [from,to); they must never be persisted as
// complete materialised buckets. Pick a stable resolution with at most 60 cells.
func Buckets(from, to int64) ([]storage.Bucket, int64) {
	steps := []int64{1, 5, 10, 50, 100, 500, 1000, 5000, 10000, 15000, 30000, 60000, 120000, 300000, 600000, 900000, 1800000, 3600000, 7200000, 21600000, 43200000, 86400000}
	step := steps[len(steps)-1]
	for _, candidate := range steps {
		step = candidate
		if (to-1)/step-from/step+1 <= 60 {
			break
		}
	}
	for (to-1)/step-from/step+1 > 60 {
		step *= 2
	}
	buckets := []storage.Bucket{}
	for start := from / step * step; start < to; start += step {
		buckets = append(buckets, storage.Bucket{From: max(from, start), To: min(to, start+step)})
	}
	return buckets, step
}

type FacetCounts struct {
	counts map[facetKey]int
	other  int
}

type facetKey struct{ namespace, value string }

// FacetLabelOK keeps the same display limits for live and archived results.
func FacetLabelOK(namespace, value string) bool {
	return value != "" && len(value) <= 256 && len(namespace) <= 256
}

func (f *FacetCounts) Add(value string) {
	f.AddCount("", value, 1)
}

func (f *FacetCounts) AddCount(namespace, value string, n int) {
	if n <= 0 {
		return
	}
	if f.counts == nil {
		f.counts = map[facetKey]int{}
	}
	key := facetKey{namespace, value}
	if !FacetLabelOK(namespace, value) || len(f.counts) >= 1000 && f.counts[key] == 0 {
		f.other += n
		return
	}
	f.counts[key] += n
}

// Query-local summaries reuse the persisted sparse duration histogram. Only
// clipped edges and queries with span/trace predicates need raw observations.
type Accumulator struct {
	histogram            map[int64]int64
	services, operations FacetCounts
}

func (b *Accumulator) AddSpan(p phos.Snapshot) {
	svc, op := SpanNames(p)
	b.AddFacets(Namespace(p), svc, op, 1)
	if !p.TimeEnd.IsZero() && !p.TimeEnd.Before(p.TimeStart) {
		b.AddDuration(HistogramValue(p), 1)
	}
}

func (b *Accumulator) AddFacets(namespace, svc, op string, n int) {
	b.services.AddCount(namespace, svc, n)
	b.operations.AddCount("", op, n)
}

func (b *Accumulator) AddDuration(v, n int64) {
	if b.histogram == nil {
		b.histogram = map[int64]int64{}
	}
	b.histogram[v] += n
}

func (b *Accumulator) Result(hist *hdr.Histogram) *storage.BucketStats {
	hist.Reset()
	for v, n := range b.histogram {
		_ = hist.RecordValues(v, n)
	}
	return &storage.BucketStats{
		Services: b.services.Result(), Operations: b.operations.Result(),
		Samples: hist.TotalCount(),
		P50:     float64(hist.ValueAtQuantile(50)) / 1000,
		P95:     float64(hist.ValueAtQuantile(95)) / 1000,
		P99:     float64(hist.ValueAtQuantile(99)) / 1000,
	}
}

func FinishBucketStats(buckets []storage.Bucket, stats []Accumulator) {
	hist := NewHistogram()
	for i := range buckets {
		buckets[i].Stats = stats[i].Result(hist)
	}
}

func (f FacetCounts) Result() storage.Facet {
	out := storage.Facet{Values: []storage.FacetValue{}, Other: f.other}
	for key, count := range f.counts {
		out.Values = append(out.Values, storage.FacetValue{Value: key.value, Count: count, ServiceNamespace: key.namespace})
	}
	sort.Slice(out.Values, func(i, j int) bool {
		if out.Values[i].Count != out.Values[j].Count {
			return out.Values[i].Count > out.Values[j].Count
		}
		if out.Values[i].ServiceNamespace != out.Values[j].ServiceNamespace {
			return out.Values[i].ServiceNamespace < out.Values[j].ServiceNamespace
		}
		return out.Values[i].Value < out.Values[j].Value
	})
	for _, value := range out.Values[min(8, len(out.Values)):] {
		out.Other += value.Count
	}
	out.Values = out.Values[:min(8, len(out.Values))]
	return out
}

// Sparse HDR-equivalent counts (1us, three significant figures). Retaining the
// top 11 bits gives the same equivalence ranges as the query histogram, without
// serializing its zero-filled count array in every second/service/operation cell.
func HistogramValue(p phos.Snapshot) int64 {
	d := min(max(int64(1), p.TimeEnd.Sub(p.TimeStart).Microseconds()), int64(3600000000000))
	shift := max(0, bits.Len64(uint64(d))-11)
	return d >> shift << shift
}

func NewHistogram() *hdr.Histogram { return hdr.New(1, 3600000000000, 3) }
func AddCounts(dst *storage.Bucket, src storage.Bucket) {
	dst.Spans += src.Spans
	dst.Errors += src.Errors
	dst.UnknownDuration += src.UnknownDuration
	for i, n := range src.DurationCounts {
		dst.DurationCounts[i] += n
	}
}

func FinishHistogram(agg *storage.Aggregates, hist *hdr.Histogram) {
	agg.P50 = float64(hist.ValueAtQuantile(50)) / 1000
	agg.P95 = float64(hist.ValueAtQuantile(95)) / 1000
	distribution := hist.Distribution()
	for bound := int64(100); bound <= 10000000000000; bound *= 10 {
		var count int64
		for _, b := range distribution {
			if b.To <= bound && (b.To > bound/10 || bound == 100) {
				count += b.Count
			}
		}
		agg.Latency = append(agg.Latency, storage.LatencyBucket{To: float64(bound) / 1000, Count: count})
	}
}
