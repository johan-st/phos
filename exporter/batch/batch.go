// Package batch adapts a durable storage sink to the non-blocking Phos exporter.
package batch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

type Config struct {
	Capacity      int
	BatchSize     int
	FlushInterval time.Duration
	WriteTimeout  time.Duration
}

type Stats struct {
	Accepted uint64
	Written  uint64 // Committed to the database or acknowledged by the publisher.
	Failed   uint64
	Dropped  uint64
}

type Exporter struct {
	sink     storage.Sink
	cfg      Config
	queue    chan phos.Snapshot
	wake     chan struct{}
	done     chan struct{}
	cancel   context.CancelFunc
	mu       sync.Mutex
	closed   bool
	stats    Stats
	lastErr  error
	progress chan struct{}
}

var _ phos.Exporter = (*Exporter)(nil)

func New(sink storage.Sink) *Exporter { return NewWithConfig(sink, Config{}) }

func NewWithConfig(sink storage.Sink, cfg Config) *Exporter {
	if cfg.Capacity <= 0 {
		cfg.Capacity = 8192
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 256
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 500 * time.Millisecond
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 5 * time.Second
	}
	cfg.BatchSize = min(cfg.BatchSize, cfg.Capacity)
	ctx, cancel := context.WithCancel(context.Background())
	e := &Exporter{sink: sink, cfg: cfg, queue: make(chan phos.Snapshot, cfg.Capacity), wake: make(chan struct{}, 1), done: make(chan struct{}), cancel: cancel, progress: make(chan struct{})}
	go e.run(ctx)
	return e
}

func (e *Exporter) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Export takes ownership of a detached snapshot. Full queues drop the newest span.
func (e *Exporter) Export(s phos.Snapshot) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		e.stats.Dropped++
		return
	}
	select {
	case e.queue <- s:
		e.stats.Accepted++
		if len(e.queue) >= e.cfg.BatchSize {
			e.signal()
		}
	default:
		e.stats.Dropped++
	}
}

func (e *Exporter) Stats() Stats { e.mu.Lock(); defer e.mu.Unlock(); return e.stats }

func (e *Exporter) run(ctx context.Context) {
	defer close(e.done)
	defer e.cancel()
	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()
	buf := make([]phos.Snapshot, e.cfg.BatchSize)
	for {
		select {
		case <-ticker.C:
		case <-e.wake:
		}
		// A single worker owns dequeueing. Never hold the statistics mutex across I/O.
		for remaining := len(e.queue); remaining > 0; {
			n := min(remaining, len(buf))
			for i := range n {
				buf[i] = <-e.queue
			}
			written, err := e.write(ctx, buf[:n])
			clear(buf[:n])
			remaining -= n
			e.mu.Lock()
			e.stats.Written += uint64(written)
			if err != nil {
				e.stats.Failed += uint64(n - written)
				e.lastErr = err
			}
			close(e.progress)
			e.progress = make(chan struct{})
			e.mu.Unlock()
		}
		e.mu.Lock()
		finished := e.closed && len(e.queue) == 0
		e.mu.Unlock()
		if finished {
			return
		}
	}
}

func (e *Exporter) write(parent context.Context, spans []phos.Snapshot) (int, error) {
	written := 0
	if e.sink == nil {
		return 0, errors.New("batch: missing sink")
	}
	ctx, cancel := context.WithTimeout(parent, e.cfg.WriteTimeout)
	defer cancel()
	var rejected error
	for attempt := 0; ; {
		if err := ctx.Err(); err != nil {
			return written, errors.Join(rejected, err)
		}
		err := e.sink.WriteBatch(ctx, spans)
		if err == nil {
			return written + len(spans), rejected
		}
		var partial *storage.PartialWriteError
		if errors.As(err, &partial) && partial.Written > 0 && partial.Written <= len(spans) {
			written += partial.Written
			spans = spans[partial.Written:]
			err = partial.Err
			if len(spans) == 0 {
				return written, errors.Join(rejected, err)
			}
		}
		// A trace limit rolls back the batch. Keep the error for Flush and
		// Shutdown, but give the remaining spans a chance to commit.
		var limit *storage.TraceLimitError
		if errors.As(err, &limit) {
			kept := limit.RetrySpans(spans)
			if len(kept) > 0 && len(kept) < len(spans) {
				rejected = errors.Join(rejected, err)
				spans = kept
				continue
			}
		}
		if attempt == 3 || errors.Is(err, storage.ErrOrigin) || errors.Is(err, storage.ErrReadOnly) ||
			errors.Is(err, storage.ErrWriterLost) || errors.Is(err, storage.ErrLimit) ||
			errors.Is(err, storage.ErrInvalidBatch) || errors.Is(err, context.Canceled) {
			return written, errors.Join(rejected, err)
		}
		delay := 50 * time.Millisecond << attempt
		var retryAfter interface{ RetryAfter() time.Duration }
		if errors.As(err, &retryAfter) {
			delay = max(delay, retryAfter.RetryAfter())
		}
		select {
		case <-ctx.Done():
			return written, errors.Join(rejected, ctx.Err())
		case <-time.After(delay):
			attempt++
		}
	}
}

// Flush waits for all spans accepted before this call. Loss counters are
// cumulative, so a later successful batch cannot hide an earlier loss.
func (e *Exporter) Flush(ctx context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	target := e.stats.Accepted
	e.signal()
	for e.stats.Written+e.stats.Failed < target {
		progress := e.progress
		e.mu.Unlock()
		select {
		case <-progress:
			e.mu.Lock()
		case <-ctx.Done():
			e.mu.Lock()
			return errors.Join(ctx.Err(), e.loss())
		}
	}
	return e.loss()
}

func (e *Exporter) loss() error {
	if e.stats.Failed == 0 && e.stats.Dropped == 0 {
		return e.lastErr
	}
	return errors.Join(fmt.Errorf("batch: %d failed, %d dropped", e.stats.Failed, e.stats.Dropped), e.lastErr)
}

// Shutdown stops acceptance and flushes the queue. The caller owns the sink.
func (e *Exporter) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	e.closed = true
	e.mu.Unlock()
	e.signal()
	select {
	case <-e.done:
		return e.Flush(ctx)
	case <-ctx.Done():
		e.cancel()
		e.mu.Lock()
		defer e.mu.Unlock()
		return errors.Join(ctx.Err(), e.loss())
	}
}

// DrainAndShutdown is for process shutdown. Drain the global span lifecycle
// before closing the queue so that open children can finish exporting.
func (e *Exporter) DrainAndShutdown(ctx context.Context) error {
	phos.DrainAndClose(ctx)
	phos.WaitForClosed()
	return e.Shutdown(ctx)
}
