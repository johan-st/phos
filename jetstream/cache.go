package jetstream

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/storage"
	js "github.com/nats-io/nats.go/jetstream"
)

type cacheable interface{ SetCache(projection.Cache) }

type entry struct {
	Archive  string
	Revision storage.Revision
	Data     json.RawMessage
}

type update struct {
	kind, key string
	value     entry
}

type cache struct {
	archive string
	buckets map[string]js.KeyValue
	ready   map[string]*atomic.Bool
	writes  chan update
	done    chan struct{}
	cancel  context.CancelFunc
}

func newCache(ctx context.Context, s *stream) *cache {
	c := &cache{ready: make(map[string]*atomic.Bool), archive: s.archive, buckets: make(map[string]js.KeyValue), writes: make(chan update, 1024), done: make(chan struct{})}
	for kind, name := range map[string]string{"trace": "PHOS_TRACES", "bucket": "PHOS_BUCKETS"} {
		kv, err := s.KeyValue(ctx, name)
		if errors.Is(err, js.ErrBucketNotFound) {
			kv, err = s.CreateKeyValue(ctx, js.KeyValueConfig{Bucket: name, Storage: js.FileStorage, History: 1, TTL: 24 * time.Hour})
			if errors.Is(err, js.ErrBucketExists) {
				kv, err = s.KeyValue(ctx, name)
			}
		}
		if err != nil {
			return nil
		}
		c.buckets[kind] = kv
		c.ready[kind] = new(atomic.Bool)
		c.ready[kind].Store(true)
	}
	bg, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	go c.run(bg)
	return c
}

func (c *cache) available() bool {
	return c.ready["trace"].Load() && c.ready["bucket"].Load()
}

func (c *cache) close() {
	c.cancel()
	<-c.done
}

func (c *cache) key(id string, r storage.Revision) string {
	return fmt.Sprintf("%s.%s.%x", c.archive, r.Epoch, sha256.Sum256([]byte(id)))
}

// Publication is best effort. A slow or unreachable KV server cannot block SQL commits.
func (c *cache) Put(kind, key string, r storage.Revision, raw []byte) {
	select {
	case c.writes <- update{kind, c.key(key, r), entry{c.archive, r, raw}}:
	default:
		c.ready[kind].Store(false)
	}
}

func (c *cache) run(ctx context.Context) {
	defer close(c.done)
	for {
		select {
		case <-ctx.Done():
			return
		case u := <-c.writes:
			raw, err := json.Marshal(u.value)
			if err == nil {
				write, cancel := context.WithTimeout(ctx, time.Second)
				_, err = c.buckets[u.kind].Put(write, u.key, raw)
				cancel()
			}
			c.ready[u.kind].Store(err == nil)
		}
	}
}

func (c *cache) Get(ctx context.Context, kind, key string, r storage.Revision) []byte {
	if !c.ready[kind].Load() {
		return nil
	}
	read, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	kv, err := c.buckets[kind].Get(read, c.key(key, r))
	if err != nil {
		if !errors.Is(err, js.ErrKeyNotFound) && ctx.Err() == nil {
			c.ready[kind].Store(false)
		}
		return nil
	}
	var e entry
	if json.Unmarshal(kv.Value(), &e) != nil || e.Archive != c.archive || e.Revision != r {
		return nil
	}
	return e.Data
}
