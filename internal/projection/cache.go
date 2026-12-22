package projection

import (
	"context"

	"github.com/johan-st/phos/storage"
)

// Cache is optional. Put queues a committed projection without blocking the writer.
// Get must only return the requested version, never a newer or older value.
type Cache interface {
	Put(kind, key string, rev storage.Revision, raw []byte)
	Get(ctx context.Context, kind, key string, rev storage.Revision) []byte
}
