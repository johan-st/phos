package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/projection"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/phoshttp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const testOTLP = `{
  "unknown": 1,
  "resourceSpans": [{
    "resource": {"attributes": [{"key":"service.name","value":{"stringValue":"checkout"}}]},
    "scopeSpans": [{
      "scope":{"name":"client","version":"1.0"},
      "spans":[{
        "traceId":"ABCDEF00000000000000000000000001", "spanId":"0000000000000001",
        "name":"GET /cart", "kind":2,
        "startTimeUnixNano":"1700000000000000001", "endTimeUnixNano":1700000000001000002,
        "attributes":[
          {"key":"big","value":{"intValue":"9223372036854775807"}},
          {"key":"items","value":{"arrayValue":{"values":[{"boolValue":true},{"doubleValue":1.5}]}}},
          {"key":"fields","value":{"kvlistValue":{"values":[{"key":"blob","value":{"bytesValue":"AQI="}}]}}}
        ],
        "status":{"code":1}
      },{
        "traceId":"abcdef00000000000000000000000001", "spanId":"0000000000000002", "parentSpanId":"0000000000000001",
        "name":"read", "kind":3, "startTimeUnixNano":"1700000000000000002","endTimeUnixNano":"1700000000001000001",
        "status":{"code":2,"message":"db failed"},
        "events":[{"name":"exception","timeUnixNano":"1700000000000000003","attributes":[{"key":"reason","value":{"stringValue":"timeout"}}]}],
        "links":[{"traceId":"00000000000000000000000000000015","spanId":"0000000000000016","attributes":[{"key":"retry","value":{"boolValue":true}}]}]
      }]
    }]
  }]
}`

func receiveApp(t *testing.T, path string) *App {
	t.Helper()
	app, err := New(Config{StoreDB: path, Receive: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func postSpans(app *App, path, media, encoding string, data []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	r.Header.Set("Content-Type", media)
	if encoding != "" {
		r.Header.Set("Content-Encoding", encoding)
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	return w
}

func TestReceiveOTLP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receive.db")
	app := receiveApp(t, path)
	w := postSpans(app, "/v1/traces", "application/json; charset=utf-8", "", []byte(testOTLP))
	if w.Code != 200 || w.Header().Get("Content-Type") != otlpJSON || w.Body.String() != "{}" {
		t.Fatalf("JSON: %d %v %s", w.Code, w.Header(), w.Body)
	}
	// Replaying the same data in another encoding must not create revisions.
	req, err := unmarshalOTLP([]byte(testOTLP), false)
	if err != nil {
		t.Fatal(err)
	}
	body, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	w = postSpans(app, "/v1/traces", otlpProto, "gzip", gzipFeed(body))
	if w.Code != 200 || w.Header().Get("Content-Type") != otlpProto || w.Body.Len() != 0 {
		t.Fatalf("protobuf: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	app = receiveApp(t, path)
	stamp, err := app.search.source.Stamp(t.Context())
	if err != nil || stamp.MaxSeq != 1 {
		t.Fatalf("unexpected stored revision %+v: %v", stamp, err)
	}
	query := "from=1699999999000&to=1700000001000&service=checkout&operation=read&errors=with"
	f := searchDone(t, app, query)
	if !f.Coverage.Complete || len(f.Summaries) != 1 || f.Summaries[0].Spans != 2 || f.Summaries[0].RootStatus != "OK" ||
		f.Aggregates.Errors != 1 || f.Aggregates.Spans != 1 {
		t.Fatalf("search: %+v %+v", f.Coverage, f.Summaries)
	}
	const id = "abcdef00000000000000000000000001"
	spans, err := app.search.source.Trace(t.Context(), id, stamp)
	if err != nil || len(spans) != 2 {
		t.Fatalf("trace: %+v %v", spans, err)
	}
	root, child := spans[0], spans[1]
	if root.Name != "checkout:GET /cart" || root.Kind != phos.Server || root.TimeStart.Nanosecond() != 1 || root.TimeEnd.Nanosecond() != 1000002 {
		t.Fatalf("root: %+v", root)
	}
	attrs := map[string]string{}
	projection.FlattenAttrs(root.Attrs, "", attrs)
	if attrs["big"] != "9223372036854775807" || attrs["items.0"] != "true" || attrs["items.1"] != "1.5" ||
		attrs["fields.blob"] != "AQI=" || attrs["otel.scope.name"] != "client" || attrs["otel.scope.version"] != "1.0" {
		t.Fatalf("missing typed attributes: %v", attrs)
	}
	if child.ParentID != root.ID || !child.Failed || child.Kind != phos.Client || len(child.Errors) != 1 || child.Errors[0].Err.Error() != "db failed" ||
		len(child.Events) != 1 || child.Events[0].Time.Nanosecond() != 3 || child.Events[0].Attrs[0].Value.String() != "timeout" ||
		len(child.Links) != 1 || child.Links[0].SpanID != "0000000000000016" || !child.Links[0].Attrs[0].Value.Bool() {
		t.Fatalf("child: %+v", child)
	}
}

func TestOTLPResourceServiceNamespace(t *testing.T) {
	app := receiveApp(t, filepath.Join(t.TempDir(), "services.db"))
	const body = `{"resourceSpans":[
	  {"resource":{"attributes":[
	    {"key":"service.namespace","value":{"stringValue":"example.app"}},
	    {"key":"service.name","value":{"stringValue":"web"}}
	  ]},"scopeSpans":[{"spans":[{
	    "traceId":"abcdef00000000000000000000000001","spanId":"0000000000000001",
	    "name":"lookup","kind":3,"startTimeUnixNano":"1700000000000000000","endTimeUnixNano":"1700000000100000000",
	    "attributes":[{"key":"service.name","value":{"stringValue":"other"}},
	                  {"key":"service.namespace","value":{"stringValue":"other"}}]
	  }]}]},
	  {"resource":{"attributes":[
	    {"key":"service.namespace","value":{"stringValue":"example.app"}},
	    {"key":"service.name","value":{"stringValue":"directory"}}
	  ]},"scopeSpans":[{"spans":[{
	    "traceId":"abcdef00000000000000000000000001","spanId":"0000000000000002","parentSpanId":"0000000000000001",
	    "name":"lookup","kind":2,"startTimeUnixNano":"1700000000010000000","endTimeUnixNano":"1700000000050000000"
	  }]}]}
	]}`
	if w := postSpans(app, "/v1/traces", otlpJSON, "", []byte(body)); w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	f := searchDone(t, app, "from=1699999999000&to=1700000001000&service_namespace=example.app&service=directory&operation=lookup")
	if f.Aggregates.Spans != 1 || len(f.Summaries) != 1 || f.Summaries[0].Service != "web" ||
		f.Summaries[0].ServiceNamespace != "example.app" || f.Summaries[0].Operation != "lookup" {
		t.Fatalf("search: %+v, %+v", f.Summaries, f.Aggregates.Services)
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dashboard/trace?trace_id="+f.Summaries[0].TraceID, nil))
	var detail traceChunk
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil || len(detail.Spans) != 2 {
		t.Fatal(err, w.Body.String())
	}
	for i, service := range []string{"web", "directory"} {
		p := detail.Spans[i]
		attrs := map[string]string{}
		for _, a := range p.Attrs {
			attrs[a.Key] = a.Value
		}
		if attrs["service.namespace"] != "example.app" || attrs["service.name"] != service || attrs["operation"] != "lookup" {
			t.Fatalf("span %d lost resource identity: %+v", i, p)
		}
	}
}

func TestNativeExporterToDashboard(t *testing.T) {
	app := receiveApp(t, filepath.Join(t.TempDir(), "native.db"))
	server := httptest.NewServer(app)
	defer server.Close()
	exp, err := phoshttp.NewExporter(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer exp.Shutdown(t.Context())
	ctx, root := phos.NewSpan(phos.WithExporter(t.Context(), exp), "orders:submit",
		phos.WithKind(phos.Server), phos.WithAttrs(slog.Group("request", slog.Uint64("id", 1<<63))))
	_, child := phos.NewSpan(ctx, "queue:send", phos.WithKind(phos.Producer),
		phos.WithLink("another-trace", "another-span", slog.Bool("retry", true)))
	child.Event("sent", slog.Duration("delay", time.Second))
	child.Fail(errors.New("send failed"), slog.Int("attempt", 2))
	root.Error(errors.New("recovered"))
	root.End()
	if err := exp.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	snap := root.Snapshot()
	resp, err := server.Client().Get(server.URL + "/dashboard/trace?trace_id=" + snap.TraceID)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var detail traceChunk
	if err := json.NewDecoder(resp.Body).Decode(&detail); err != nil || resp.StatusCode != 200 || !detail.Complete ||
		len(detail.Spans) != 2 || detail.Summary.Service != "orders" || detail.Summary.Events != 1 {
		t.Fatalf("detail: %+v, %v", detail, err)
	}
	stamp, err := app.search.source.Stamp(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	spans, err := app.search.source.Trace(t.Context(), snap.TraceID, stamp)
	if err != nil || len(spans) != 2 {
		t.Fatalf("stored spans: %+v %v", spans, err)
	}
	for _, got := range spans {
		want := snap
		if got.ID != snap.ID {
			want = child.Snapshot()
		}
		a, _ := tracejsonl.Marshal(got)
		b, _ := tracejsonl.Marshal(want)
		if !bytes.Equal(a, b) {
			t.Fatalf("native snapshot changed\n%s\n%s", a, b)
		}
	}
}

func TestReceiverRejectsBadBatchesAtomically(t *testing.T) {
	app := receiveApp(t, filepath.Join(t.TempDir(), "receive.db"))
	raw, err := tracejsonl.Marshal(phos.Snapshot{TraceID: "t", ID: "s", TimeStart: time.Unix(1, 0), TimeEnd: time.Unix(2, 0)})
	if err != nil {
		t.Fatal(err)
	}
	large := make([]byte, maxReceiveBytes+1)
	for _, tc := range []struct {
		name, path, media, coding string
		body                      []byte
		code                      int
	}{
		{"wrong type", "/v1/traces", "text/plain", "", nil, 415},
		{"wrong encoding", "/v1/traces", otlpJSON, "br", nil, 415},
		{"bad gzip", "/v1/traces", otlpJSON, "gzip", []byte("bad"), 400},
		{"large", "/v1/traces", otlpProto, "", large, 413},
		{"inflated", "/v1/traces", otlpProto, "gzip", gzipFeed(large), 413},
		{"bad protobuf", "/v1/traces", otlpProto, "", []byte{0xff}, 400},
		{"trailing data", "/v1/traces", otlpJSON, "", []byte(testOTLP + "{}"), 400},
		{"zero id", "/v1/traces", otlpJSON, "", []byte(strings.Replace(testOTLP, "0000000000000002\",", "0000000000000000\",", 1)), 400},
		{"non-hex id", "/v1/traces", otlpJSON, "", []byte(strings.Replace(testOTLP, "0000000000000002", "000000000000000z", 1)), 400},
		{"self parent", "/v1/traces", otlpJSON, "", []byte(strings.Replace(testOTLP, "0000000000000002\",", "0000000000000001\",", 1)), 400},
		{"short id", "/v1/traces", otlpJSON, "", []byte(strings.Replace(testOTLP, "0000000000000002\",", "123\",", 1)), 400},
		{"reversed timestamps", "/v1/traces", otlpJSON, "", []byte(strings.Replace(testOTLP, "1700000000001000001", "1", 1)), 400},
		{"bad second line", tracejsonl.HTTPPath, tracejsonl.ContentType, "", append(raw, '\n', '{', '}'), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := postSpans(app, tc.path, tc.media, tc.coding, tc.body)
			var st struct{ Message string }
			var err error
			if tc.media == otlpProto {
				field, typ, n := protowire.ConsumeTag(w.Body.Bytes())
				if field != 2 || typ != protowire.BytesType || n < 0 {
					t.Fatal("missing status message")
				}
				st.Message, n = protowire.ConsumeString(w.Body.Bytes()[n:])
				if n < 0 {
					t.Fatal("invalid status message")
				}
			} else {
				err = json.Unmarshal(w.Body.Bytes(), &st)
			}
			if err != nil || w.Code != tc.code || st.Message == "" {
				t.Fatalf("status=%d body=%q err=%v", w.Code, w.Body, err)
			}
		})
	}
	for _, tc := range []struct{ media, body string }{{otlpJSON, "{}"}, {otlpProto, ""}} {
		if w := postSpans(app, "/v1/traces", tc.media, "", []byte(tc.body)); w.Code != 200 {
			t.Fatalf("empty %s status=%d", tc.media, w.Code)
		}
	}
	stamp, err := app.search.source.Stamp(t.Context())
	if err != nil || stamp.MaxSeq != 0 {
		t.Fatalf("bad or empty batch advanced store: %+v %v", stamp, err)
	}
}

func TestReceiverOriginIsolation(t *testing.T) {
	app, store, path := storedApp(t)
	if err := store.bindOrigin(context.Background(), "native:existing", "test"); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/v1/traces", tracejsonl.HTTPPath} {
		if w := postSpans(app, route, otlpJSON, "", []byte(testOTLP)); w.Code != 404 {
			t.Fatalf("archive exposed %s: %d", route, w.Code)
		}
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{
		{Receive: true}, {Receive: true, StoreDB: path},
		{Receive: true, StoreDB: "unused", TraceDB: "other"},
		{Receive: true, StoreDB: "unused", GCPProject: "example"},
		{Receive: true, StoreDB: "unused", DemoJaegerURL: "http://example.test"},
	} {
		if other, err := New(cfg); err == nil {
			_ = other.Close()
			t.Fatalf("accepted conflicting config %+v", cfg)
		}
	}
}

func TestReceiverUnavailable(t *testing.T) {
	app := receiveApp(t, filepath.Join(t.TempDir(), "receive.db"))
	w := httptest.NewRecorder()
	app.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/traces", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "POST" {
		t.Fatalf("GET status=%d Allow=%q", w.Code, w.Header().Get("Allow"))
	}
	slots := app.receiver.slots
	for range cap(slots) {
		slots <- struct{}{}
	}
	w = postSpans(app, "/v1/traces", otlpJSON, "", []byte(testOTLP))
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("busy status=%d headers=%v", w.Code, w.Header())
	}
	for range cap(slots) {
		<-slots
	}
	if err := app.receiver.store.backend.Close(); err != nil {
		t.Fatal(err)
	}
	w = postSpans(app, "/v1/traces", otlpJSON, "", []byte(testOTLP))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed archive status=%d", w.Code)
	}
}
