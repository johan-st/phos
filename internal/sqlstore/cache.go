package sqlstore

import (
	"context"
	"encoding/json"

	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/storage"
)

type cachedRow struct {
	kind, key string
	raw       []byte
}

func cellKey(k projection.Key) string {
	raw, _ := json.Marshal(k)
	return string(raw)
}

func (s *Store) SetCache(c projection.Cache) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cache = c
}

func (s *Store) getCache() projection.Cache {
	s.cacheMu.RLock()
	defer s.cacheMu.RUnlock()
	return s.cache
}

func (s *Store) CachedSummary(ctx context.Context, id string, r storage.Revision) (storage.Summary, bool) {
	var summary storage.Summary
	if c := s.getCache(); c != nil {
		raw := c.Get(ctx, "trace", id, r)
		if len(raw) > 0 && json.Unmarshal(raw, &summary) == nil && summary.TraceID == id {
			return summary, true
		}
	}
	return storage.Summary{}, false
}
