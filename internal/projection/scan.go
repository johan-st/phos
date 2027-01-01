package projection

import (
	"context"
	"errors"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

// Projected readers may skip loading raw spans for complete seconds.
type projected interface {
	Summaries(context.Context, storage.Query, storage.Revision, func(storage.Summary) error) error
	Cells(context.Context, storage.Query, storage.Revision, int64, int64, bool, func(Key, Cell) error) error
}

type Visitor interface {
	Visit(context.Context, storage.Query, storage.Revision, func([]phos.Snapshot) error) error
}

// Visit also works with a third-party Reader exposing only the public page API.
func Visit(ctx context.Context, reader storage.Reader, q storage.Query, r storage.Revision, visit func([]phos.Snapshot) error) error {
	if v, ok := reader.(Visitor); ok {
		return v.Visit(ctx, q, r, visit)
	}
	q.Offset, q.Limit = 0, 256
	for {
		page, err := reader.Search(ctx, q, r)
		if err != nil {
			return err
		}
		for _, t := range page.Summaries {
			spans, e := reader.Trace(ctx, t.TraceID, r)
			if e != nil {
				return e
			}
			if e = visit(spans); e != nil {
				return e
			}
		}
		q.Offset += len(page.Summaries)
		if q.Offset >= page.Total {
			return nil
		}
		if len(page.Summaries) == 0 {
			return errors.New("storage returned an empty intermediate page")
		}
	}
}

// Output streams unbounded results into a caller-owned spool.
type Output struct {
	Summary func(storage.Summary) error
	Facets  func(namespace, service, operation string, count int) error
}

const MaxQueryTime = 9223372036854

func Validate(q storage.Query) error {
	if q.From < 0 || q.To <= q.From || q.To > MaxQueryTime || q.Window < 0 {
		return errors.New("invalid storage query time range")
	}
	if q.MinDuration < 0 || q.MaxDuration < 0 || (q.MaxDuration != 0 && q.MaxDuration < q.MinDuration) {
		return errors.New("invalid trace duration")
	}
	switch q.Sort {
	case "", "latest", "slowest", "errors":
	default:
		return errors.New("invalid sort")
	}
	switch q.Errors {
	case "", "all", "with", "without":
	default:
		return errors.New("invalid error filter")
	}
	return nil
}

func SortValue(t storage.Summary, sort string) float64 {
	switch sort {
	case "slowest":
		return t.Duration
	case "errors":
		return float64(t.Errors)
	default:
		return t.Start
	}
}

// Scan pins summaries, facet counts and the histogram to a single revision.
// Only the two edges of an aligned column require raw data.
func Scan(ctx context.Context, reader storage.Reader, q storage.Query, r storage.Revision, out Output) (storage.Aggregates, error) {
	a := storage.Aggregates{BucketVersion: 1, DurationBounds: DurationBounds}
	if err := Validate(q); err != nil {
		return a, err
	}
	a.Buckets, a.BucketWidth = Buckets(q.From, q.To)
	stats := make([]Accumulator, len(a.Buckets))
	hist := NewHistogram()
	summary := func(t storage.Summary) error {
		a.Traces++
		if t.Errors > 0 {
			a.ErrorTraces++
		}
		if out.Summary != nil {
			return out.Summary(t)
		}
		return nil
	}
	facets := func(namespace, service, operation string, count int) error {
		if count == 0 || out.Facets == nil {
			return nil
		}
		return out.Facets(namespace, service, operation, count)
	}
	if p, ok := reader.(projected); ok && BucketCompatible(q) {
		if err := p.Summaries(ctx, q, r, summary); err != nil {
			return a, err
		}
		for i := range a.Buckets {
			b, col := &a.Buckets[i], &stats[i]
			emit := func(k Key, c Cell) error {
				AddCounts(b, c.Counts)
				for v, n := range c.Histogram {
					col.AddDuration(v, n)
					if err := hist.RecordValues(v, n); err != nil {
						return err
					}
				}
				remaining := c.Counts.Spans
				for ns, n := range c.Namespaces {
					col.AddFacets(ns, k.Service, k.Operation, n)
					if err := facets(ns, k.Service, k.Operation, n); err != nil {
						return err
					}
					remaining -= n
				}
				col.AddFacets("", k.Service, k.Operation, remaining)
				return facets("", k.Service, k.Operation, remaining)
			}
			lo, hi := (b.From+Width-1)/Width*Width, b.To/Width*Width
			if lo >= hi {
				if err := p.Cells(ctx, q, r, b.From, b.To, false, emit); err != nil {
					return a, err
				}
				continue
			}
			if err := p.Cells(ctx, q, r, lo, hi, true, emit); err != nil {
				return a, err
			}
			if err := p.Cells(ctx, q, r, b.From, lo, false, emit); err != nil {
				return a, err
			}
			if err := p.Cells(ctx, q, r, hi, b.To, false, emit); err != nil {
				return a, err
			}
		}
	} else {
		err := Visit(ctx, reader, q, r, func(spans []phos.Snapshot) error {
			t := Summarize(spans)
			if !SummaryMatches(t, q) {
				return nil
			}
			matched := false
			for _, p := range spans {
				if !MatchSpan(p, q) {
					continue
				}
				matched = true
				idx := int(p.TimeStart.UnixMilli()/a.BucketWidth - q.From/a.BucketWidth)
				AddSpan(&a.Buckets[idx], p)
				stats[idx].AddSpan(p)
				if !p.TimeEnd.IsZero() && !p.TimeEnd.Before(p.TimeStart) {
					if err := hist.RecordValue(HistogramValue(p)); err != nil {
						return err
					}
				}
				svc, op := SpanNames(p)
				if err := facets(Namespace(p), svc, op, 1); err != nil {
					return err
				}
			}
			if matched {
				return summary(t)
			}
			return nil
		})
		if err != nil {
			return a, err
		}
	}
	for i := range a.Buckets {
		a.Spans += a.Buckets[i].Spans
		a.Errors += a.Buckets[i].Errors
	}
	FinishBucketStats(a.Buckets, stats)
	FinishHistogram(&a, hist)
	return a, ctx.Err()
}
