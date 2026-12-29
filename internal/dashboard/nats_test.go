package dashboard

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/exporter/batch"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/jetstream"
	"github.com/johan-st/phos/storage"
)

func TestJetStreamDashboard(t *testing.T) {
	for _, driver := range []string{"sqlite", "postgres"} {
		t.Run(driver, func(t *testing.T) {
			cfg := Config{StoreDB: filepath.Join(t.TempDir(), "archive.db"), Storage: ArchiveConfig{Driver: driver, Archive: "test"}, NATS: true}
			if driver == "postgres" {
				cfg.Storage.DSN, cfg.Storage.Archive = testserver.Postgres(t)
				cfg.StoreDB = ""
			}
			nc := testserver.NATS(t)
			cfg.NATSURL = nc.ConnectedUrl()
			app, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var writers sync.WaitGroup
			for i := range 3 {
				publisher, err := jetstream.NewPublisher(ctx, nc, cfg.Storage.Archive)
				if err != nil {
					t.Fatal(err)
				}
				writers.Go(func() {
					exp := batch.New(publisher)
					start := time.Now().Add(-time.Second)
					exp.Export(phos.Snapshot{ID: "root", TraceID: fmt.Sprint(i), Name: "web:handle", TimeStart: start, TimeEnd: start.Add(time.Millisecond)})
					if err := exp.Shutdown(ctx); err != nil {
						t.Error(err)
					}
				})
			}
			writers.Wait()
			testserver.Eventually(t, func() bool {
				return app.search.source.Health().Checkpoint == 3
			})
			response := httptest.NewRecorder()
			app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/dashboard/metadata", nil))
			var m sourceMetadata
			if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &m) != nil ||
				m.Health.Checkpoint != 3 || m.Health.Incomplete || m.Health.Lag != 0 || !m.Health.CacheAvailable ||
				strings.Contains(response.Body.String(), cfg.NATSURL) || (cfg.Storage.DSN != "" && strings.Contains(response.Body.String(), cfg.Storage.DSN)) {
				t.Fatal("bad JetStream health", response.Code, m.Health)
			}
			f := searchDone(t, app, "service=web")
			if len(f.Summaries) != 3 || f.Aggregates.Spans != 3 || f.Aggregates.Traces != 3 {
				t.Fatal("missing traces", len(f.Summaries), f.Aggregates.Spans, f.Coverage)
			}
			response = httptest.NewRecorder()
			app.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/dashboard/trace?trace_id=0", nil))
			if response.Code != 200 || !strings.Contains(response.Body.String(), "web:handle") {
				t.Fatal(response.Code)
			}
			cfg.NATS = false
			reader, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if h := reader.search.source.Health(); h.Checkpoint != 3 || h.Incomplete {
				t.Fatal("reader progress", h)
			}
		})
	}
}

func TestSavedTraceLimitNotice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	store, err := openDashboardStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.backend.Ingest(t.Context(), storage.Batch{
		Source:     "jetstream:prod:generation",
		Checkpoint: &storage.Checkpoint{Name: "nats:prod", Sequence: 17, Value: `{"dropped_spans":2}`},
	})
	if closeErr := store.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	reader, err := New(Config{StoreDB: path})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	response := httptest.NewRecorder()
	reader.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/dashboard/metadata", nil))
	var m sourceMetadata
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &m) != nil {
		t.Fatal(response.Code)
	}
	h := m.Health
	if h.Checkpoint != 17 || !h.Incomplete || h.DroppedSpans != 2 || h.RetentionGap ||
		!strings.Contains(h.Notice, "2 spans") || strings.Contains(h.Notice, "retention gap") {
		t.Fatalf("incorrect limit notice after restart: %+v", h)
	}
}

func TestRejectMixedInputs(t *testing.T) {
	for _, cfg := range []Config{{TraceDB: "source"}, {DemoJaegerURL: "http://example.invalid"}, {GCPProject: "example"}} {
		cfg.StoreDB, cfg.NATS = filepath.Join(t.TempDir(), "db"), true
		if app, err := New(cfg); err == nil {
			app.Close()
			t.Fatal("accepted multiple ingestion sources")
		}
	}
}
