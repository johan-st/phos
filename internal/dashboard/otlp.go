package dashboard

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	collector "go.opentelemetry.io/proto/slim/otlp/collector/trace/v1"
	common "go.opentelemetry.io/proto/slim/otlp/common/v1"
	trace "go.opentelemetry.io/proto/slim/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// OTLP JSON uses hex IDs, while protojson interprets every bytes field as
// base64. Both ID lengths (16 and 32 hex digits) are whole base64 quanta.
// Recover those digits before validating them. Other bytes fields keep
// their normal protobuf representation.
func jsonOTLPID(raw []byte, size int) ([]byte, error) {
	if len(raw) != size*3/2 {
		return nil, errors.New("invalid OTLP ID length")
	}
	return hex.DecodeString(base64.StdEncoding.EncodeToString(raw))
}

func unmarshalOTLP(data []byte, binary bool) (*collector.ExportTraceServiceRequest, error) {
	req := new(collector.ExportTraceServiceRequest)
	if binary {
		if err := (proto.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 64}).Unmarshal(data, req); err != nil {
			return nil, errors.New("invalid OTLP protobuf")
		}
		return req, nil
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 64}).Unmarshal(data, req); err != nil {
		return nil, errors.New("invalid OTLP JSON")
	}
	for _, r := range req.ResourceSpans {
		for _, group := range r.ScopeSpans {
			for _, span := range group.Spans {
				var err error
				if span.TraceId, err = jsonOTLPID(span.TraceId, 16); err != nil {
					return nil, err
				}
				if span.SpanId, err = jsonOTLPID(span.SpanId, 8); err != nil {
					return nil, err
				}
				if len(span.ParentSpanId) > 0 {
					if span.ParentSpanId, err = jsonOTLPID(span.ParentSpanId, 8); err != nil {
						return nil, err
					}
				}
				for _, link := range span.Links {
					if link.TraceId, err = jsonOTLPID(link.TraceId, 16); err != nil {
						return nil, err
					}
					if link.SpanId, err = jsonOTLPID(link.SpanId, 8); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return req, nil
}

func decodeOTLP(data []byte, binary bool) ([]phos.Snapshot, error) {
	req, err := unmarshalOTLP(data, binary)
	if err != nil {
		return nil, err
	}
	var out []phos.Snapshot
	// Bound resource and scope attributes repeated across many small spans.
	budget := int64(searchMaxTraceBytes)
	for _, resource := range req.ResourceSpans {
		attrs := otlpAttrs(resource.Resource.GetAttributes())
		for _, group := range resource.ScopeSpans {
			if len(group.Spans) == 0 {
				continue
			}
			if len(group.Spans) > tracejsonl.MaxBatchSpans-len(out) {
				return nil, errSourceLimit
			}
			scope := group.Scope
			shared := attrs
			if scope.GetName() != "" {
				shared = append(shared, slog.String("otel.scope.name", scope.Name))
			}
			if scope.GetVersion() != "" {
				shared = append(shared, slog.String("otel.scope.version", scope.Version))
			}
			if len(scope.GetAttributes()) > 0 {
				shared = append(shared, slog.Attr{Key: "otel.scope.attributes", Value: slog.GroupValue(otlpAttrs(scope.Attributes)...)})
			}
			budget -= int64(estimatedAttrBytes(shared)) * int64(len(group.Spans))
			if budget < 0 {
				return nil, errSourceLimit
			}
			for _, span := range group.Spans {
				s, err := otlpSnapshot(span, shared)
				if err != nil {
					return nil, err
				}
				out = append(out, s)
			}
		}
	}
	return out, nil
}

func estimatedAttrBytes(attrs []slog.Attr) int {
	size := 0
	for _, a := range attrs {
		size += 40 + len(a.Key)
		switch a.Value.Kind() {
		case slog.KindString:
			size += len(a.Value.String())
		case slog.KindGroup:
			size += estimatedAttrBytes(a.Value.Group())
		}
	}
	return size
}

func validOTLPID(b []byte, size int) bool {
	return len(b) == size && len(bytes.Trim(b, "\x00")) != 0
}

func otlpSnapshot(span *trace.Span, shared []slog.Attr) (phos.Snapshot, error) {
	parent := span.ParentSpanId
	if !validOTLPID(span.TraceId, 16) || !validOTLPID(span.SpanId, 8) || span.Name == "" ||
		(len(parent) != 0 && len(parent) != 8) || bytes.Equal(parent, span.SpanId) {
		return phos.Snapshot{}, errors.New("invalid OTLP span identity or name")
	}
	start, end := span.StartTimeUnixNano, span.EndTimeUnixNano
	if start == 0 || end < start || end > math.MaxInt64 {
		return phos.Snapshot{}, errors.New("invalid OTLP span timestamps")
	}
	p := phos.Snapshot{
		TraceID: hex.EncodeToString(span.TraceId), ID: hex.EncodeToString(span.SpanId),
		Name: span.Name, TimeStart: time.Unix(0, int64(start)).UTC(), TimeEnd: time.Unix(0, int64(end)).UTC(),
		Attrs: make([]slog.Attr, 0, len(shared)+len(span.Attributes)+2),
	}
	if validOTLPID(parent, 8) {
		p.ParentID = hex.EncodeToString(parent)
	}
	switch span.Kind {
	case trace.Span_SPAN_KIND_SERVER:
		p.Kind = phos.Server
	case trace.Span_SPAN_KIND_CLIENT:
		p.Kind = phos.Client
	case trace.Span_SPAN_KIND_PRODUCER:
		p.Kind = phos.Producer
	case trace.Span_SPAN_KIND_CONSUMER:
		p.Kind = phos.Consumer
	}
	p.Attrs = mergeOTelAttrs(shared, otlpAttrs(span.Attributes))
	for _, event := range span.Events {
		if event.TimeUnixNano > math.MaxInt64 {
			return phos.Snapshot{}, errors.New("invalid OTLP event timestamp")
		}
		e := phos.SnapshotEvent{Name: event.Name, Attrs: otlpAttrs(event.Attributes)}
		if event.TimeUnixNano != 0 {
			e.Time = time.Unix(0, int64(event.TimeUnixNano)).UTC()
		}
		p.Events = append(p.Events, e)
	}
	for _, link := range span.Links {
		if !validOTLPID(link.TraceId, 16) || !validOTLPID(link.SpanId, 8) {
			return phos.Snapshot{}, errors.New("invalid OTLP span link")
		}
		p.Links = append(p.Links, phos.SnapshotLink{TraceID: hex.EncodeToString(link.TraceId), SpanID: hex.EncodeToString(link.SpanId), Attrs: otlpAttrs(link.Attributes)})
	}
	normalizeOTelSpan(&p, span.Status.GetCode(), span.Status.GetMessage())
	return p, nil
}

// Phos has one attribute list. Preserve the resource's service identity
// when a span repeats a service key with a different value.
func mergeOTelAttrs(resource, span []slog.Attr) []slog.Attr {
	attrs := make([]slog.Attr, 0, len(resource)+len(span)+2)
	attrs = append(attrs, resource...)
	for _, a := range span {
		if (a.Key == "service.name" || a.Key == "service.namespace") &&
			slices.ContainsFunc(resource, func(r slog.Attr) bool { return r.Key == a.Key }) {
			continue
		}
		attrs = append(attrs, a)
	}
	return attrs
}

func otlpAttrs(in []*common.KeyValue) []slog.Attr {
	out := make([]slog.Attr, len(in))
	for i, a := range in {
		out[i] = slog.Attr{Key: a.Key, Value: otlpValue(a.Value)}
	}
	return out
}

func otlpValue(v *common.AnyValue) slog.Value {
	if v == nil {
		return slog.StringValue("")
	}
	switch x := v.Value.(type) {
	case *common.AnyValue_IntValue:
		return slog.Int64Value(x.IntValue)
	case *common.AnyValue_BoolValue:
		return slog.BoolValue(x.BoolValue)
	case *common.AnyValue_DoubleValue:
		return slog.Float64Value(x.DoubleValue)
	case *common.AnyValue_BytesValue:
		return slog.StringValue(base64.StdEncoding.EncodeToString(x.BytesValue))
	case *common.AnyValue_KvlistValue:
		return slog.GroupValue(otlpAttrs(x.KvlistValue.Values)...)
	case *common.AnyValue_ArrayValue:
		items := make([]slog.Attr, len(x.ArrayValue.Values))
		for i, val := range x.ArrayValue.Values {
			items[i] = slog.Attr{Key: strconv.Itoa(i), Value: otlpValue(val)}
		}
		return slog.GroupValue(items...)
	default:
		return slog.StringValue(v.GetStringValue())
	}
}

// Apply the same dashboard naming, search keys and error semantics to direct
// OTLP submissions and Jaeger's OTLP query results.
func normalizeOTelSpan(s *phos.Snapshot, code trace.Status_StatusCode, message string) {
	var service string
	s.Failed = code == trace.Status_STATUS_CODE_ERROR
	for _, a := range s.Attrs {
		if a.Key == "service.name" && a.Value.Kind() == slog.KindString && a.Value.String() != "" {
			service = a.Value.String()
		}
		if a.Key == "error" && a.Value.Kind() == slog.KindBool && a.Value.Bool() {
			s.Failed = true
		}
	}
	if code != trace.Status_STATUS_CODE_UNSET {
		label := "OK"
		if s.Failed {
			label = "ERROR"
		}
		s.Attrs = append(s.Attrs, slog.String("otel.status_code", label))
	}
	if message != "" && s.Failed {
		s.Errors = append(s.Errors, phos.SnapshotError{Err: errors.New(message)})
	}
	s.Attrs = append(s.Attrs, slog.String("operation", s.Name))
	if service != "" {
		s.Name = service + ":" + s.Name
	}
}
