// Package storage defines the contracts for writing and querying Phos archives.
package storage

import (
	"context"
	"errors"
	"io"

	"github.com/johan-st/phos"
)

var (
	ErrSourceChanged = errors.New("source changed; refresh the query")
	ErrLimit         = errors.New("source candidate or trace-size limit reached")
	ErrOrigin        = errors.New("dashboard database belongs to a different input; choose another database")
	ErrWriterLost    = errors.New("archive writer session lost, reopen the archive")
	ErrWriterBusy    = errors.New("archive already has an active writer")
	ErrReadOnly      = errors.New("archive is read-only")
	ErrInvalidBatch  = errors.New("invalid span batch")
)

// Sink accepts completed spans. A successful write means the destination
// committed the batch or acknowledged publication to durable storage.
type Sink interface {
	WriteBatch(context.Context, []phos.Snapshot) error
}

// PartialWriteError reports a durably written prefix of a split batch.
// Retry only spans[Written:]. Ordinary sink errors report no confirmed prefix.
type PartialWriteError struct {
	Written int
	Err     error
}

func (e *PartialWriteError) Error() string { return e.Err.Error() }
func (e *PartialWriteError) Unwrap() error { return e.Err }

// Batch binds a single input to an archive and optionally advances its checkpoint.
// Source defaults to "phos" for direct writes. A nonempty Notice is persisted.
type Batch struct {
	Source     string
	Notice     string
	Spans      []phos.Snapshot
	Checkpoint *Checkpoint
}

// Checkpoint is an opaque resume token. Nonzero Sequence values identify
// ordered deliveries and must never be applied twice or move backwards.
type Checkpoint struct {
	Name, Value string
	Sequence    uint64
}

// Writer commits spans, summaries, buckets and the checkpoint atomically.
// Identical spans and checkpoint-only writes do not advance the data revision.
type Writer interface {
	Ingest(context.Context, Batch) (Revision, error)
	Checkpoint(context.Context, string) (Checkpoint, error)
}

// Reader pins every page and detail read to the supplied revision.
type Reader interface {
	Revision(context.Context) (Revision, error)
	Trace(context.Context, string, Revision) ([]phos.Snapshot, error)
	Search(context.Context, Query, Revision) (Page, error)
}

// Aggregator optionally supplies full-population statistics independent of pagination.
type Aggregator interface {
	Buckets(context.Context, Query, Revision) ([]Bucket, error)
}

type Store interface {
	Writer
	Reader
	io.Closer
}

type direct struct{ writer Writer }

func NewSink(w Writer) Sink { return direct{w} }

func (s direct) WriteBatch(ctx context.Context, spans []phos.Snapshot) error {
	_, err := s.writer.Ingest(ctx, Batch{Source: "phos", Spans: spans})
	return err
}
