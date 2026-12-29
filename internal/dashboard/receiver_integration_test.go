package dashboard

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/phoshttp"
	"github.com/johan-st/phos/storage"
	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const receiverTestTrace = "abcdef00000000000000000000000001"

func TestReceiverRejectMixedInputsBeforeOpeningStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.db")
	app, err := New(Config{Receive: true, StoreDB: path, NATS: true})
	if err == nil {
		_ = app.Close()
		t.Fatal("accepted simultaneous HTTP and JetStream ingestion")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected rejection before creating the SQLite archive, stat error %v", err)
	}
}

func TestReceiverPostgresWriterAndReader(t *testing.T) {
	dsn, archive := testserver.Postgres(t)
	cfg := Config{Receive: true, Storage: ArchiveConfig{Driver: "postgres", DSN: dsn, Archive: archive}}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	w := postSpans(app, "/v1/traces", otlpJSON, "", []byte(testOTLP))
	if w.Code != http.StatusOK {
		t.Fatalf("POST returned %d %s", w.Code, w.Body)
	}
	second, err := New(cfg)
	if second != nil {
		_ = second.Close()
	}
	if !errors.Is(err, storage.ErrWriterBusy) {
		t.Fatalf("second writer returned %v", err)
	}
	cfg.Receive = false
	reader, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	stamp, err := reader.search.source.Stamp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spans, err := reader.search.source.Trace(t.Context(), receiverTestTrace, stamp)
	if err != nil || len(spans) != 2 {
		t.Fatalf("reader got %d spans, error %v", len(spans), err)
	}
}

func TestReceiverMixedTraceLimit(t *testing.T) {
	const other = "abcdef00000000000000000000000099"
	path := filepath.Join(t.TempDir(), "limit.db")
	app := receiveApp(t, path)
	store := app.receiver.store
	mixed := strings.Replace(testOTLP, receiverTestTrace, other, 1)
	mixed = strings.Replace(mixed, `, "parentSpanId":"0000000000000001"`, "", 1)
	first, err := decodeOTLP([]byte(mixed), false)
	if err != nil {
		t.Fatal(err)
	}
	seed := make([]phos.Snapshot, 25000)
	for i := range seed {
		seed[i] = phos.Snapshot{TraceID: receiverTestTrace, ID: fmt.Sprintf("%016x", i+3), Name: "web:existing",
			TimeStart: first[0].TimeStart, TimeEnd: first[0].TimeEnd}
	}
	if err := store.ingest(t.Context(), seed, "", ""); err != nil {
		t.Fatal(err)
	}
	before, err := store.Stamp(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	for _, media := range []string{otlpJSON, otlpProto} {
		t.Run(strings.TrimPrefix(media, "application/"), func(t *testing.T) {
			body := []byte(mixed)
			if media == otlpProto {
				req, err := unmarshalOTLP(body, false)
				if err != nil {
					t.Fatal(err)
				}
				body, err = proto.Marshal(req)
				if err != nil {
					t.Fatal(err)
				}
			}
			w := postSpans(app, "/v1/traces", media, "", body)
			now, err := store.Stamp(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			kept, err := store.Trace(t.Context(), other, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(kept) != 1 || kept[0].ID != "0000000000000002" || now.MaxSeq != before.MaxSeq+1 {
				t.Errorf("stored %d independent spans, revision delta %d, want 1 and 1 even on replay", len(kept), now.MaxSeq-before.MaxSeq)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("mixed batch returned HTTP %d, want partial success", w.Code)
			}
			var response collector.ExportTraceServiceResponse
			if media == otlpJSON {
				err = protojson.Unmarshal(w.Body.Bytes(), &response)
			} else {
				err = proto.Unmarshal(w.Body.Bytes(), &response)
			}
			if err != nil || response.GetPartialSuccess().GetRejectedSpans() != 1 || response.GetPartialSuccess().GetErrorMessage() == "" {
				t.Fatalf("expected one rejection, got %v, error %v", &response, err)
			}
		})
	}
	if h := store.Health(); !h.Incomplete || h.DroppedSpans != 2 || h.BackendError != "" {
		t.Fatalf("limit status: %+v", h)
	}
	t.Run("all rejected", func(t *testing.T) {
		w := postSpans(app, "/v1/traces", otlpJSON, "", []byte(testOTLP))
		var response collector.ExportTraceServiceResponse
		if err := protojson.Unmarshal(w.Body.Bytes(), &response); err != nil || w.Code != http.StatusOK || response.GetPartialSuccess().GetRejectedSpans() != 2 {
			t.Fatalf("all rejected: %d %v %v", w.Code, &response, err)
		}
		if h := store.Health(); h.DroppedSpans != 4 || h.BackendError != "" || h.Error != "" {
			t.Fatalf("status: %+v", h)
		}
	})
	t.Run("native exporter", func(t *testing.T) {
		server := httptest.NewServer(app)
		defer server.Close()
		exp, err := phoshttp.NewExporter(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		exp.Export(first[0])
		// Span IDs are scoped to a trace. Excluding one must not drop the other.
		valid := first[0]
		valid.TraceID = other
		exp.Export(valid)
		if err := exp.Shutdown(t.Context()); !errors.Is(err, storage.ErrLimit) {
			t.Fatalf("expected limit error, got %v", err)
		}
		if stats := exp.Stats(); stats.Accepted != 2 || stats.Failed != 1 || stats.Written != 1 {
			t.Fatalf("stats: %+v", stats)
		}
		now, err := store.Stamp(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		kept, err := store.Trace(t.Context(), other, now)
		if err != nil || len(kept) != 2 || now.MaxSeq != before.MaxSeq+2 {
			t.Fatalf("kept %d spans, revision %d, error %v", len(kept), now.MaxSeq, err)
		}
	})
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := receiveApp(t, path)
	if h := reopened.receiver.store.Health(); !h.Incomplete || h.DroppedSpans != 4 {
		t.Fatalf("lost OTLP coverage after restart: %+v", h)
	}
}

func TestReceiverLargeSpanDetail(t *testing.T) {
	t.Run("compressible", func(t *testing.T) {
		checkLargeDetail(t, strings.Repeat("x", 300<<10), false)
	})
	t.Run("exceeds compressed limit", func(t *testing.T) {
		raw := make([]byte, 1<<20)
		_, _ = rand.NewChaCha8([32]byte{}).Read(raw)
		checkLargeDetail(t, base64.StdEncoding.EncodeToString(raw), true)
	})
}

func checkLargeDetail(t *testing.T, value string, truncated bool) {
	t.Helper()
	app := receiveApp(t, filepath.Join(t.TempDir(), "detail.db"))
	large := strings.Replace(testOTLP, `"intValue":"9223372036854775807"`, `"stringValue":"`+value+`"`, 1)
	w := postSpans(app, "/v1/traces", otlpJSON, "", []byte(large))
	if w.Code != http.StatusOK {
		t.Fatalf("POST returned %d %s", w.Code, w.Body)
	}
	server := httptest.NewServer(app)
	defer server.Close()
	cursor, revision := "", ""
	for i, id := range []string{"0000000000000001", "0000000000000002"} {
		path := server.URL + "/dashboard/trace?trace_id=" + receiverTestTrace + "&cursor=" + url.QueryEscape(cursor)
		resp, err := server.Client().Get(path)
		if err != nil {
			t.Fatal(err)
		}
		var page traceChunk
		err = json.NewDecoder(resp.Body).Decode(&page)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || len(page.Spans) != 1 || page.Spans[0].ID != id {
			t.Fatalf("page %d: HTTP %d, %d spans, error %v, reason %q", i, resp.StatusCode, len(page.Spans), err, page.Reason)
		}
		if i == 0 {
			if page.Cursor == "" || page.Complete || page.Revision == "" {
				t.Fatal("missing continuation")
			}
			cursor, revision = page.Cursor, page.Revision
			if !truncated && !resp.Uncompressed {
				t.Fatal("expected compressed response")
			}
			found := false
			for _, a := range page.Spans[0].Attrs {
				if a.Key == "big" && a.Value == value {
					found = true
				}
			}
			if found == truncated {
				t.Fatalf("full attribute visible=%t, truncated=%t", found, truncated)
			}
		} else if page.Cursor != "" || page.Revision != revision || page.Complete == truncated || (page.Reason != "") != truncated {
			t.Fatalf("unexpected last page: complete=%t reason=%q", page.Complete, page.Reason)
		}
	}
	rev, err := app.search.source.Stamp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stored, err := app.search.source.Trace(t.Context(), receiverTestTrace, rev)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored %d spans, error %v", len(stored), err)
	}
	for _, a := range stored[0].Attrs {
		if a.Key == "big" && a.Value.String() == value {
			return
		}
	}
	t.Fatal("archived attribute was truncated")
}
