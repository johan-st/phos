package projection

import (
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

type Group struct {
	TraceID, Name      string
	Spans              []phos.Snapshot
	StartedAt, EndedAt time.Time
	Failed             bool
}

func Groups(spans []phos.Snapshot) []Group {
	grouped := map[string]map[string]phos.Snapshot{}
	for _, s := range spans {
		id := s.TraceID
		if id == "" {
			id = s.ID
		}
		if grouped[id] == nil {
			grouped[id] = map[string]phos.Snapshot{}
		}
		grouped[id][s.ID] = s
	}
	groups := make([]Group, 0, len(grouped))
	for id, byID := range grouped {
		items := make([]phos.Snapshot, 0, len(byID))
		for _, s := range byID {
			items = append(items, s)
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].TimeStart.Equal(items[j].TimeStart) {
				return items[i].ID < items[j].ID
			}
			return items[i].TimeStart.Before(items[j].TimeStart)
		})
		g := Group{TraceID: id, Name: items[0].Name, Spans: items, StartedAt: items[0].TimeStart, EndedAt: items[0].TimeEnd}
		rootFound := false
		for _, s := range items {
			_, parentExists := byID[s.ParentID]
			if !rootFound && (s.ParentID == "" || !parentExists) {
				g.Name = s.Name
				rootFound = true
			}
			if s.TimeStart.Before(g.StartedAt) {
				g.StartedAt = s.TimeStart
			}
			if s.TimeEnd.After(g.EndedAt) {
				g.EndedAt = s.TimeEnd
			}
			g.Failed = g.Failed || Failed(s)
		}
		groups = append(groups, g)
	}
	return groups
}

func Failed(s phos.Snapshot) bool { return s.Failed || len(s.Errors) > 0 }
func ErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func EventTime(t, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback
	}
	return t
}

func textMatches(s phos.Snapshot, query string) bool {
	q := strings.ToLower(query)
	if q == "" {
		return true
	}
	contains := func(s string) bool { return strings.Contains(strings.ToLower(s), q) }
	var attrsMatch func([]slog.Attr) bool
	attrsMatch = func(attrs []slog.Attr) bool {
		for _, a := range attrs {
			v := a.Value.Resolve()
			if contains(a.Key) || contains(v.String()) {
				return true
			}
			if v.Kind() == slog.KindGroup && attrsMatch(v.Group()) {
				return true
			}
		}
		return false
	}
	if contains(s.TraceID) || contains(s.ID) || contains(s.Name) || attrsMatch(s.Attrs) {
		return true
	}
	for _, event := range s.Events {
		if contains(event.Name) || attrsMatch(event.Attrs) {
			return true
		}
	}
	for _, failure := range s.Errors {
		if contains(ErrorMessage(failure.Err)) || attrsMatch(failure.Attrs) {
			return true
		}
	}
	return false
}

func SpanNames(s phos.Snapshot) (string, string) {
	var service, operation string
	for _, a := range s.Attrs {
		if a.Key == "service.name" && a.Value.Kind() == slog.KindString && a.Value.String() != "" {
			service = a.Value.String()
		}
		if a.Key == "operation" {
			operation = a.Value.String()
		}
	}
	// A colon inside an explicitly named service's operation is literal.
	// Only strip a legacy prefix when it agrees with the resource.
	prefix, rest, prefixed := strings.Cut(s.Name, ":")
	if prefixed && service == "" {
		service = prefix
	}
	if operation == "" {
		operation = s.Name
		if prefixed && prefix == service && rest != "" {
			operation = rest
		}
	}
	return service, operation
}

// Namespace is independent of the service name. Dots in either value are
// literal, so a displayed label must never be split to recover the identity.
func Namespace(s phos.Snapshot) string {
	for i := len(s.Attrs) - 1; i >= 0; i-- {
		a := s.Attrs[i]
		if a.Key == "service.namespace" && a.Value.Kind() == slog.KindString {
			return a.Value.String()
		}
	}
	return ""
}

func FlattenAttrs(attrs []slog.Attr, prefix string, out map[string]string) {
	for _, a := range attrs {
		v := a.Value.Resolve()
		if v.Kind() == slog.KindGroup {
			FlattenAttrs(v.Group(), prefix+a.Key+".", out)
		} else {
			out[prefix+a.Key] = v.String()
		}
	}
}

func MatchSpan(s phos.Snapshot, q storage.Query) bool {
	n := s.TimeStart.UnixMilli()
	if n < q.From || n >= q.To {
		return false
	}
	svc, op := SpanNames(s)
	if q.Service != "" && !strings.EqualFold(svc, q.Service) || q.Operation != "" && op != q.Operation {
		return false
	}
	if q.ServiceNamespace != "" && Namespace(s) != q.ServiceNamespace {
		return false
	}
	if len(q.Attributes) == 0 {
		return textMatches(s, q.Text)
	}
	attrs := map[string]string{}
	FlattenAttrs(s.Attrs, "", attrs)
	for k, v := range q.Attributes {
		if got, ok := attrs[k]; !ok || got != v {
			return false
		}
	}
	return textMatches(s, q.Text)
}

func Summarize(spans []phos.Snapshot) storage.Summary {
	if len(spans) == 0 {
		return storage.Summary{}
	}
	g := Groups(spans)[0]
	t := storage.Summary{TraceID: g.TraceID, Name: g.Name, Start: Millis(g.StartedAt), End: Millis(g.EndedAt), Spans: len(g.Spans), RootStatus: "unknown"}
	t.UnknownDuration = g.EndedAt.IsZero() || g.EndedAt.Before(g.StartedAt)
	if !t.UnknownDuration {
		t.Duration = float64(g.EndedAt.Sub(g.StartedAt)) / float64(time.Millisecond)
	}
	ids := map[string]bool{}
	for _, p := range g.Spans {
		ids[p.ID] = true
	}
	rootFound := false
	hasRoot := false
	for _, p := range g.Spans {
		hasRoot = hasRoot || p.ParentID == ""
	}
	for _, p := range g.Spans {
		if Failed(p) {
			t.Errors++
		}
		t.Events += len(p.Events)
		if p.ParentID != "" && !ids[p.ParentID] {
			t.Incomplete = true
		}
		if !rootFound && (p.ParentID == "" || !hasRoot && !ids[p.ParentID]) {
			rootFound = true
			t.Service, t.Operation = SpanNames(p)
			t.ServiceNamespace = Namespace(p)
			if p.ParentID == "" {
				for _, a := range p.Attrs {
					switch a.Key {
					case "http.status_code", "http.response.status_code", "status_code":
						t.RootStatus = "HTTP " + a.Value.String()
					case "otel.status_code":
						if t.RootStatus == "unknown" {
							t.RootStatus = a.Value.String()
						}
					}
				}
				if Failed(p) {
					t.RootStatus = "error"
				}
			}
		}
	}
	if !rootFound {
		t.Incomplete = true
	}
	return t
}

func Millis(t time.Time) float64 {
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixMilli()) + float64(t.Nanosecond()%1000000)/1e6
}

func SummaryMatches(t storage.Summary, q storage.Query) bool {
	if q.MinDuration > 0 || q.MaxDuration > 0 {
		if t.UnknownDuration || t.Duration < float64(q.MinDuration) || (q.MaxDuration > 0 && t.Duration > float64(q.MaxDuration)) {
			return false
		}
	}
	return (q.TraceID == "" || t.TraceID == q.TraceID) && (q.Errors != "with" || t.Errors > 0) && (q.Errors != "without" || t.Errors == 0)
}

// The time index covers service and operation. Namespace predicates need the
// original span, including on archives written before namespaces were indexed.
func IndexCompatible(q storage.Query) bool {
	return q.ServiceNamespace == "" && q.Text == "" && len(q.Attributes) == 0
}

func BucketCompatible(q storage.Query) bool {
	return IndexCompatible(q) && q.TraceID == "" && q.MinDuration == 0 && q.MaxDuration == 0 && (q.Errors == "" || q.Errors == "all")
}
