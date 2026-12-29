package dashboard

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	otlpProto       = "application/x-protobuf"
	otlpJSON        = "application/json"
	maxReceiveBytes = tracejsonl.MaxBatchBytes
	httpDroppedKey  = "http_dropped_spans"
)

type traceReceiver struct {
	store   *dashboardStore
	slots   chan struct{}
	writeMu sync.Mutex
}

func (h *traceReceiver) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	native := r.URL.Path == tracejsonl.HTTPPath
	binary := !native && media == otlpProto
	if binary {
		w.Header().Set("Content-Type", otlpProto)
	} else {
		w.Header().Set("Content-Type", otlpJSON)
	}
	fail := func(code int, message string) {
		var body []byte
		if binary {
			// google.rpc.Status.message is field 2. HTTP supplies the status code.
			body = protowire.AppendString(protowire.AppendTag(nil, 2, protowire.BytesType), message)
		} else {
			body, _ = json.Marshal(map[string]string{"message": message})
		}
		w.WriteHeader(code)
		_, _ = w.Write(body)
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(http.StatusMethodNotAllowed, "expected POST")
		return
	}
	if err != nil || (native && media != tracejsonl.ContentType) || (!native && !binary && media != otlpJSON) {
		fail(http.StatusUnsupportedMediaType, "unsupported trace content type")
		return
	}
	select {
	case h.slots <- struct{}{}:
		defer func() { <-h.slots }()
	default:
		w.Header().Set("Retry-After", "1")
		fail(http.StatusTooManyRequests, "trace receiver busy")
		return
	}

	if r.ContentLength > maxReceiveBytes {
		fail(http.StatusRequestEntityTooLarge, "trace request exceeds 4 MiB")
		return
	}
	var reader io.Reader = http.MaxBytesReader(w, r.Body, maxReceiveBytes)
	switch strings.ToLower(strings.TrimSpace(strings.Join(r.Header.Values("Content-Encoding"), ","))) {
	case "", "identity":
	case "gzip":
		z, err := gzip.NewReader(reader)
		if err != nil {
			fail(http.StatusBadRequest, "invalid gzip header")
			return
		}
		defer z.Close()
		reader = z
	default:
		fail(http.StatusUnsupportedMediaType, "unsupported content encoding")
		return
	}
	data, err := io.ReadAll(io.LimitReader(reader, maxReceiveBytes+1))
	var tooLarge *http.MaxBytesError
	if len(data) > maxReceiveBytes || errors.As(err, &tooLarge) {
		fail(http.StatusRequestEntityTooLarge, "trace request exceeds 4 MiB")
		return
	}
	if err != nil {
		fail(http.StatusBadRequest, "invalid trace body")
		return
	}

	var spans []phos.Snapshot
	if native {
		spans, err = decodeNative(data)
	} else {
		spans, err = decodeOTLP(data, binary)
	}
	if errors.Is(err, errSourceLimit) {
		fail(http.StatusRequestEntityTooLarge, "trace batch exceeds receiver limits")
		return
	}
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	rejected, err := h.ingest(r.Context(), spans, native)
	if err != nil {
		var limit *storage.TraceLimitError
		switch {
		case native && errors.As(err, &limit):
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(tracejsonl.TraceLimit{Message: limit.Error(), TraceID: limit.TraceID, RejectedIDs: limit.RejectedIDs})
		case errors.Is(err, errSourceLimit):
			fail(http.StatusRequestEntityTooLarge, "trace exceeds archive limits")
		default:
			fail(http.StatusServiceUnavailable, "trace archive unavailable")
		}
		return
	}
	var response collector.ExportTraceServiceResponse
	if rejected > 0 {
		response.PartialSuccess = &collector.ExportTracePartialSuccess{
			RejectedSpans: int64(rejected), ErrorMessage: "trace exceeds archive limits",
		}
	}
	var body []byte
	if binary {
		body, err = proto.Marshal(&response)
	} else {
		body, err = protojson.Marshal(&response)
	}
	if err != nil {
		fail(http.StatusInternalServerError, "cannot encode trace response")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Native requests are atomic so exporter/batch can account for rejected IDs.
// OTLP clients do not retry partial success. Commit every admissible span
// before returning the rejection count, including when several traces are full.
func (h *traceReceiver) ingest(ctx context.Context, spans []phos.Snapshot, native bool) (int, error) {
	if len(spans) == 0 {
		return 0, nil
	}
	// Decode concurrently, then serialize each retry sequence with its
	// checkpoint update. A fully rejected request still records coverage.
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	rejected := 0
	for {
		var key, value string
		var dropped uint64
		if rejected > 0 {
			dropped = h.store.Health().DroppedSpans + uint64(rejected)
			key, value = httpDroppedKey, strconv.FormatUint(dropped, 10)
		}
		err := h.store.ingest(ctx, spans, key, value)
		if err == nil {
			if rejected > 0 {
				h.store.mu.Lock()
				h.store.health.DroppedSpans = dropped
				h.store.health.Incomplete = true
				h.store.mu.Unlock()
			}
			return rejected, nil
		}
		var limit *storage.TraceLimitError
		if native || !errors.As(err, &limit) {
			return 0, err
		}
		kept := limit.RetrySpans(spans)
		if len(kept) == len(spans) {
			return 0, err
		}
		rejected += len(spans) - len(kept)
		spans = kept
	}
}

func decodeNative(data []byte) ([]phos.Snapshot, error) {
	var spans []phos.Snapshot
	for line := range bytes.Lines(data) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if len(spans) >= tracejsonl.MaxBatchSpans {
			return nil, errSourceLimit
		}
		s, err := tracejsonl.Unmarshal(line)
		if err != nil || !tracejsonl.ValidSpan(s) {
			return nil, errors.New("invalid Phos span")
		}
		spans = append(spans, s)
	}
	if len(spans) == 0 {
		return nil, errors.New("expected a Phos snapshot")
	}
	return spans, nil
}
