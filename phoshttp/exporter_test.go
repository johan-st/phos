package phoshttp_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/exporter/batch"
	"github.com/johan-st/phos/phoshttp"
	"github.com/johan-st/phos/storage"
)

func TestConcurrentExportAndFlush(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var requests, spans atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/prefix/v1/phos/spans" || r.Header.Get("Content-Type") != "application/x-ndjson" {
			t.Errorf("unexpected request %s %s %s", r.Method, r.URL, r.Header)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		spans.Add(int32(bytes.Count(data, []byte{'\n'})))
		if requests.Add(1) == 1 {
			close(started)
			<-release
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	exp, err := phoshttp.NewExporter(server.URL + "/prefix")
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Shutdown(t.Context())
	defer unblock()
	ctx := phos.WithExporter(t.Context(), exp)
	finish := func() {
		_, span := phos.NewSpan(ctx, "api:request")
		span.End()
	}
	finish()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("export did not start")
	}
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(finish)
	}
	wg.Wait()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := exp.Flush(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled flush: %v", err)
	}
	unblock()
	if err := exp.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || spans.Load() != 101 {
		t.Fatalf("requests=%d spans=%d", requests.Load(), spans.Load())
	}
}

func testSpan(id string) phos.Snapshot {
	now := time.Unix(1, 0).UTC()
	return phos.Snapshot{TraceID: "t", ID: id, Name: "request", TimeStart: now, TimeEnd: now}
}

func TestExporterErrors(t *testing.T) {
	for _, raw := range []string{"", "localhost:9094", "http://", "file:///dashboard", "http://example.test?query=1", "http://example.test/#invalid", "http://user:password@example.test"} {
		if _, err := phoshttp.NewExporter(raw); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); w.WriteHeader(http.StatusBadRequest) }))
	defer server.Close()
	exp, err := phoshttp.NewExporter(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Shutdown(t.Context())
	exp.Export(phos.Snapshot{})
	if err := exp.Flush(t.Context()); !errors.Is(err, storage.ErrInvalidBatch) {
		t.Fatalf("invalid span: %v", err)
	}
	exp.Export(testSpan("bad"))
	if err := exp.Flush(t.Context()); err == nil || !strings.Contains(err.Error(), "400") || requests.Load() != 1 {
		t.Fatalf("permanent failure: %v, requests=%d", err, requests.Load())
	}
	big := testSpan("large")
	big.Name = strings.Repeat("x", 4<<20)
	exp.Export(big)
	if err := exp.Shutdown(t.Context()); !errors.Is(err, storage.ErrLimit) || requests.Load() != 1 {
		t.Fatalf("oversized span: %v, requests=%d", err, requests.Load())
	}
	if stats := exp.Stats(); stats.Accepted != 3 || stats.Failed != 3 || stats.Written != 0 {
		t.Fatal(stats)
	}
}

func TestSinkSplitsAndRetriesOnlyUnacknowledgedSuffix(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || len(data) > 4<<20 {
			t.Errorf("request size %d, error %v", len(data), err)
		}
		n := requests.Add(1)
		want := "second"
		if n == 1 {
			want = "first"
		}
		if !bytes.Contains(data, []byte(`"id":"`+want+`"`)) || bytes.Count(data, []byte{'\n'}) != 1 {
			t.Errorf("wrong payload for request %d", n)
		}
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	sink, err := phoshttp.NewSink(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	exp := batch.NewWithConfig(sink, batch.Config{BatchSize: 2})
	for _, id := range []string{"first", "second"} {
		span := testSpan(id)
		span.Name = strings.Repeat("z", 2<<20)
		exp.Export(span)
	}
	if err := exp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := exp.Stats(); got.Accepted != 2 || got.Written != 2 || got.Failed != 0 || requests.Load() != 3 {
		t.Fatalf("stats=%+v requests=%d", got, requests.Load())
	}
}

func TestSinkHonorsRetryAfterAndTimeout(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	sink, err := phoshttp.NewSink(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := sink.WriteBatch(ctx, []phos.Snapshot{testSpan("canceled")}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	exp := batch.NewWithConfig(sink, batch.Config{WriteTimeout: 300 * time.Millisecond})
	exp.Export(testSpan("busy"))
	if err := exp.Shutdown(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown: %v", err)
	}
	if requests.Load() != 1 || exp.Stats().Failed != 1 {
		t.Fatalf("requests=%d stats=%+v", requests.Load(), exp.Stats())
	}
}
