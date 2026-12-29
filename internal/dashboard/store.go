package dashboard

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/jetstream"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/postgres"
	"github.com/johan-st/phos/storage/sqlite"
)

// ArchiveConfig is shared by the server and historical import commands.
type ArchiveConfig struct {
	Driver  string
	DSN     string
	Archive string
}

func (cfg ArchiveConfig) open(ctx context.Context, path string, writing bool) (*dashboardStore, error) {
	var backend storage.Store
	var err error
	kind := "dashboard sqlite"
	switch cfg.Driver {
	case "", "sqlite":
		backend, err = sqlite.Open(path)
	case "postgres":
		kind = "dashboard postgres"
		if cfg.Archive == "" {
			cfg.Archive = "default"
		}
		if writing {
			backend, err = postgres.Open(ctx, cfg.DSN, cfg.Archive)
		} else {
			backend, err = postgres.OpenReader(ctx, cfg.DSN, cfg.Archive)
		}
	default:
		return nil, errors.New("unknown storage driver")
	}
	if err != nil {
		return nil, err
	}
	return wrapStore(ctx, backend, kind)
}

func openDashboardStore(path string) (*dashboardStore, error) {
	return (ArchiveConfig{}).open(context.Background(), path, true)
}

// dashboardStore coordinates import lifetimes and disk-backed search results.
// Persistence and projections belong to the selected archive.
type dashboardStore struct {
	backend    storage.Store
	consumer   *jetstream.Consumer
	origin     string
	mu         sync.Mutex
	health     sourceHealth
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	resultsDir string
}

func wrapStore(ctx context.Context, backend storage.Store, kind string) (*dashboardStore, error) {
	s := &dashboardStore{backend: backend, health: sourceHealth{Kind: kind, RetentionKnown: true}}
	fail := func(err error) (*dashboardStore, error) { backend.Close(); return nil, err }
	if err := s.refreshProgress(ctx, true); err != nil {
		return fail(err)
	}
	var err error
	s.resultsDir, err = os.MkdirTemp("", "dashboard-results-")
	if err != nil {
		return fail(err)
	}
	return s, nil
}

// A reader may serve a different process's archive without a NATS connection.
// Recover durable progress, including any known gap, from the database.
func (s *dashboardStore) refreshProgress(ctx context.Context, initial bool) error {
	var origin, notice string
	if source, ok := s.backend.(interface {
		Source(context.Context) (string, string, error)
	}); ok {
		var err error
		origin, notice, err = source.Source(ctx)
		if err != nil {
			return err
		}
	}
	last, err := s.backend.Checkpoint(ctx, "updated_at")
	if err != nil {
		return err
	}
	updated, _ := strconv.ParseInt(last.Value, 10, 64)
	progress, err := jetstream.SavedHealth(ctx, s.backend, origin)
	if err != nil {
		return err
	}
	var native nativeCheckpoint
	var httpDropped uint64
	if strings.HasPrefix(origin, "native:") {
		native, err = s.nativeProgress(ctx)
		if err != nil {
			return err
		}
	} else if origin == "http" {
		value, err := s.checkpoint(ctx, httpDroppedKey)
		if err != nil {
			return err
		}
		if value != "" {
			httpDropped, err = strconv.ParseUint(value, 10, 64)
			if err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if initial {
		s.health.Notice = notice
	}
	s.health.LastSuccess = max(s.health.LastSuccess, updated)
	if httpDropped > 0 {
		s.health.DroppedSpans = max(s.health.DroppedSpans, httpDropped)
		s.health.Incomplete = true
	} else if native.Seq > 0 {
		s.health.setNativeProgress(native)
	} else if progress.Checkpoint > 0 {
		s.health.Checkpoint = progress.Checkpoint
		s.health.Incomplete = progress.Incomplete
		s.health.RetentionGap = progress.RetentionGap
		s.health.DroppedSpans = progress.DroppedSpans
	}
	return nil
}

func (s *dashboardStore) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	err := s.backend.Close()
	return errors.Join(err, os.RemoveAll(s.resultsDir))
}

func (s *dashboardStore) Health() sourceHealth {
	s.mu.Lock()
	h := s.health
	s.mu.Unlock()
	if s.consumer != nil {
		status := s.consumer.Health()
		h.Lag = status.Lag
		h.Checkpoint = status.Checkpoint
		h.Incomplete = status.Incomplete
		h.RetentionGap = status.RetentionGap
		h.DroppedSpans = status.DroppedSpans
		h.CacheAvailable = status.CacheAvailable
		h.LastSuccess = max(h.LastSuccess, status.LastSuccess)
		if status.Error != "" {
			h.Error = status.Error
		}
	}
	if h.Incomplete {
		h.Notice = "Archive coverage is incomplete."
		if h.RetentionGap {
			h.Notice += " JetStream retention gap detected."
		}
		if h.DroppedSpans > 0 {
			unit := "spans"
			if h.DroppedSpans == 1 {
				unit = "span"
			}
			h.Notice += fmt.Sprintf(" Skipped %d %s exceeding trace limits.", h.DroppedSpans, unit)
		}
	}
	return h
}

func (s *dashboardStore) backendStatus(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.health.BackendError = ""
	} else if !errors.Is(err, context.Canceled) {
		s.health.BackendError = "archive operation failed"
	}
}

func (s *dashboardStore) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if errors.Is(err, storage.ErrWriterLost) && s.cancel != nil {
			s.cancel()
		}
		s.health.Error = err.Error()
	} else {
		s.health.Error = ""
		s.health.LastSuccess = time.Now().UnixMilli()
	}
}

func (s *dashboardStore) Stamp(ctx context.Context) (sourceStamp, error) {
	r, err := s.backend.Revision(ctx)
	s.backendStatus(err)
	return r, err
}

func (s *dashboardStore) Trace(ctx context.Context, id string, r sourceStamp) ([]phos.Snapshot, error) {
	out, err := s.backend.Trace(ctx, id, r)
	s.backendStatus(err)
	return out, err
}

func (s *dashboardStore) CachedSummary(ctx context.Context, id string, r sourceStamp) (traceSummary, bool) {
	if cached, ok := s.backend.(summaryCache); ok {
		return cached.CachedSummary(ctx, id, r)
	}
	return traceSummary{}, false
}

func (s *dashboardStore) Visit(ctx context.Context, q searchQuery, r sourceStamp, f func([]phos.Snapshot) error) (bool, error) {
	return false, projection.Visit(ctx, s.backend, q, r, f)
}

func (s *dashboardStore) Services(ctx context.Context) ([]string, error) {
	if b, ok := s.backend.(interface {
		Services(context.Context) ([]string, error)
	}); ok {
		services, err := b.Services(ctx)
		if err == nil && s.consumer == nil {
			err = s.refreshProgress(ctx, false)
		}
		s.backendStatus(err)
		return services, err
	}
	return nil, errors.New("service listing unavailable")
}

func (s *dashboardStore) checkpoint(ctx context.Context, key string) (string, error) {
	cp, err := s.backend.Checkpoint(ctx, key)
	return cp.Value, err
}

func (s *dashboardStore) bindOrigin(ctx context.Context, origin, notice string) error {
	s.mu.Lock()
	same := s.origin == origin && s.health.Notice == notice
	s.mu.Unlock()
	if same {
		return nil
	}
	_, err := s.backend.Ingest(ctx, storage.Batch{Source: origin, Notice: notice})
	s.backendStatus(err)
	if err == nil {
		s.mu.Lock()
		s.origin = origin
		s.health.Notice = notice
		s.mu.Unlock()
	}
	return err
}

func (s *dashboardStore) ingest(ctx context.Context, spans []phos.Snapshot, key, value string) error {
	s.mu.Lock()
	source := s.origin
	s.mu.Unlock()
	b := storage.Batch{Source: source, Spans: spans}
	if key != "" {
		b.Checkpoint = &storage.Checkpoint{Name: key, Value: value}
	}
	r, err := s.backend.Ingest(ctx, b)
	if source == "http" && errors.Is(err, storage.ErrLimit) {
		// The receiver handles trace limits as a per-request outcome.
		return err
	}
	s.backendStatus(err)
	if err == nil && key != "native" {
		s.mu.Lock()
		s.health.Checkpoint = uint64(r.MaxSeq)
		s.mu.Unlock()
	}
	s.record(err)
	return err
}

func originID(path string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(path))) }

// A failed page can replay the committed prefix. Only the last batch advances the cursor.
func (s *dashboardStore) ingestPage(ctx context.Context, spans []phos.Snapshot, key, value string) error {
	for len(spans) > 256 {
		if err := s.ingest(ctx, spans[:256], "", ""); err != nil {
			return err
		}
		spans = spans[256:]
	}
	return s.ingest(ctx, spans, key, value)
}
