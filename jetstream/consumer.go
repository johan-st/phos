package jetstream

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
)

type Health struct {
	Checkpoint     uint64
	Lag            uint64
	Incomplete     bool
	RetentionGap   bool
	DroppedSpans   uint64
	CacheAvailable bool
	LastSuccess    int64
	Error          string
}

// SavedHealth recovers a consumer's checkpoint for a read-only dashboard.
func SavedHealth(ctx context.Context, store storage.Writer, source string) (Health, error) {
	token, ok := strings.CutPrefix(source, "jetstream:")
	if !ok {
		return Health{}, nil
	}
	archive, _, _ := strings.Cut(token, ":")
	cp, err := store.Checkpoint(ctx, "nats:"+archive)
	if err != nil {
		return Health{}, err
	}
	return checkpointHealth(cp)
}

type Consumer struct {
	store           storage.Store
	nc              *nats.Conn
	consumer        js.Consumer
	source          string
	checkpoint      string
	cache           *cache
	release         func() error
	running, closed bool
	mu              sync.Mutex
	health          Health
}

// NewConsumer creates one durable, sequential delivery lane per archive.
// The database epoch prevents two different databases from sharing its cursor.
func NewConsumer(ctx context.Context, nc *nats.Conn, archive string, store storage.Store) (_ *Consumer, resultErr error) {
	s, err := open(ctx, nc, archive)
	if err != nil {
		return nil, err
	}
	r, err := store.Revision(ctx)
	if err != nil {
		return nil, err
	}
	c := &Consumer{store: store, nc: nc, source: "jetstream:" + archive + ":" + s.generation, checkpoint: "nats:" + archive}
	if owner, ok := store.(interface{ AcquireConsumer() (func() error, error) }); ok {
		c.release, err = owner.AcquireConsumer()
		if err != nil {
			return nil, err
		}
		defer func() {
			if resultErr != nil {
				_ = c.release()
			}
		}()
	}
	cp, err := store.Checkpoint(ctx, c.checkpoint)
	if err != nil {
		return nil, err
	}
	c.health, err = checkpointHealth(cp)
	if err != nil {
		return nil, err
	}
	name := "phos_" + archive
	c.consumer, err = s.Stream.Consumer(ctx, name)
	create := errors.Is(err, js.ErrConsumerNotFound)
	if err != nil && !create {
		return nil, err
	}
	if !create {
		cfg := c.consumer.CachedInfo().Config
		if cfg.Metadata["phos_epoch"] != r.Epoch || cfg.FilterSubject != s.subject || cfg.MaxAckPending != 1 || cfg.AckPolicy != js.AckExplicitPolicy {
			return nil, errors.New("JetStream durable belongs to another archive or has incompatible settings")
		}
	}
	// Reject an incompatible database before creating a durable for it.
	if _, err = store.Ingest(ctx, storage.Batch{Source: c.source, Notice: "JetStream archive"}); err != nil {
		return nil, err
	}
	if create {
		cfg := js.ConsumerConfig{
			Durable: name, FilterSubject: s.subject, MaxAckPending: 1, AckPolicy: js.AckExplicitPolicy,
			AckWait: 30 * time.Second, Metadata: map[string]string{"phos_epoch": r.Epoch},
		}
		if cp.Sequence != 0 {
			cfg.DeliverPolicy = js.DeliverByStartSequencePolicy
			cfg.OptStartSeq = cp.Sequence + 1
		}
		c.consumer, err = s.Stream.CreateConsumer(ctx, cfg)
	}
	if err != nil {
		return nil, err
	}
	info, err := c.consumer.Info(ctx)
	if err != nil {
		return nil, err
	}
	if info.Config.Metadata["phos_epoch"] != r.Epoch {
		return nil, errors.New("JetStream durable belongs to another archive")
	}
	c.health.Lag = info.NumPending + uint64(info.NumAckPending)
	if db, ok := store.(cacheable); ok {
		cacheCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		c.cache = newCache(cacheCtx, s)
		cancel()
		if c.cache != nil {
			db.SetCache(c.cache)
		}
	}
	return c, nil
}

// Close releases cache resources after Run returns. The caller owns the archive.
func (c *Consumer) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if c.running {
		return storage.ErrWriterBusy
	}
	c.closed = true
	if c.cache != nil {
		c.store.(cacheable).SetCache(nil)
		c.cache.close()
	}
	if c.release != nil {
		return c.release()
	}
	return nil
}

func (c *Consumer) Health() Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.health
	h.CacheAvailable = !c.closed && c.cache != nil && c.nc.IsConnected() && c.cache.available()
	return h
}

// Run stops on cancellation. Database failures leave the delivery unacknowledged
// so later updates cannot overtake the failed batch.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.closed || c.running {
		c.mu.Unlock()
		return storage.ErrWriterBusy
	}
	c.running = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()
	for ctx.Err() == nil {
		fetch, cancel := context.WithTimeout(ctx, time.Second)
		msg, err := c.consumer.Next(js.FetchContext(fetch))
		cancel()
		if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			continue
		}
		reason := "JetStream fetch failed"
		if err == nil {
			work, stop := context.WithTimeout(ctx, 25*time.Second)
			err = c.commit(work, msg)
			reason = "JetStream archive commit failed"
			if err == nil {
				err = msg.DoubleAck(work)
				reason = "JetStream acknowledgment failed"
			}
			stop()
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			c.mu.Lock()
			c.health.Error = reason
			c.mu.Unlock()
			if errors.Is(err, storage.ErrWriterLost) {
				return err
			}
			if errors.Is(err, js.ErrConsumerDeleted) || errors.Is(err, js.ErrStreamNotFound) {
				return errors.New(reason)
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	return ctx.Err()
}

// Commit is deliberately separate from acknowledgment. Stream sequences are
// shared across subjects, so use the publisher's previous-subject link for gaps.
func (c *Consumer) commit(ctx context.Context, msg js.Msg) error {
	meta, err := msg.Metadata()
	if err != nil {
		return err
	}
	seq := meta.Sequence.Stream
	cp, err := c.store.Checkpoint(ctx, c.checkpoint)
	if err != nil {
		return err
	}
	h, err := checkpointHealth(cp)
	if err != nil {
		return err
	}
	if seq > cp.Sequence {
		prev, err := strconv.ParseUint(msg.Headers().Get(previousHeader), 10, 64)
		if err != nil || prev >= seq {
			return storage.ErrInvalidBatch
		}
		// Zero also means the subject was idle long enough for every
		// acknowledged message to expire. Only a newer predecessor proves loss.
		if prev > cp.Sequence {
			h.RetentionGap = true
		}
		cp.Sequence = seq
		var spans []phos.Snapshot
		for _, line := range bytes.Split(bytes.TrimSpace(msg.Data()), []byte{'\n'}) {
			span, err := tracejsonl.Unmarshal(line)
			if err != nil || span.ID == "" {
				return storage.ErrInvalidBatch
			}
			spans = append(spans, span)
		}
		if err = c.ingest(ctx, spans, &cp, &h); err != nil {
			return err
		}
	}
	h.Checkpoint = cp.Sequence
	h.Incomplete = h.RetentionGap || h.DroppedSpans > 0
	h.Lag = meta.NumPending
	h.LastSuccess = time.Now().UnixMilli()
	c.mu.Lock()
	c.health = h
	c.mu.Unlock()
	return nil
}
