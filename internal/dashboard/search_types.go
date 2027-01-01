package dashboard

// Schema 3 separates dataset queries from selected-trace detail. These are data
// contracts: labels, layout, navigation and interaction stay in Gleam.
import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

const searchPageSize = 100
const searchMaxSummaries = 10000
const searchMaxTraceBytes = 50 * 1024 * 1024

var errSourceLimit = storage.ErrLimit
var errSourceChanged = storage.ErrSourceChanged

type traceSummary = storage.Summary
type timeBucket = storage.Bucket
type latencyBucket = storage.LatencyBucket
type facetValue = storage.FacetValue
type searchFacet = storage.Facet
type searchAggregates = storage.Aggregates
type searchQuery = storage.Query
type sourceStamp = storage.Revision

const durationBinCount = storage.DurationBinCount

func parseSearchQuery(raw string, now time.Time) (searchQuery, error) {
	v, err := url.ParseQuery(raw)
	q := searchQuery{Window: 900000, Sort: "latest", Attributes: map[string]string{}}
	if err != nil {
		return q, err
	}
	if s := v.Get("window"); s != "" {
		q.Window, err = strconv.ParseInt(s, 10, 64)
		if err != nil || q.Window < 60000 || q.Window > 365*24*60*60*1000 {
			return q, errors.New("invalid live window")
		}
	}
	q.To = now.UnixMilli()
	q.From = q.To - q.Window
	if v.Get("from") != "" || v.Get("to") != "" {
		q.From, err = strconv.ParseInt(v.Get("from"), 10, 64)
		if err != nil {
			return q, errors.New("invalid range start")
		}
		q.To, err = strconv.ParseInt(v.Get("to"), 10, 64)
		// SQLite timestamps are signed nanoseconds; validate before converting.
		if err != nil || q.From < 0 || q.To <= q.From || q.To > 9223372036854 {
			return q, errors.New("invalid range end")
		}
		q.Window = 0
	}
	q.Text = strings.TrimSpace(v.Get("q"))
	q.Service = v.Get("service")
	q.ServiceNamespace = v.Get("service_namespace")
	q.Operation = v.Get("operation")
	q.TraceID = v.Get("exact_trace")
	q.Errors = v.Get("errors")
	if q.Errors == "" && v.Get("failed_only") != "" {
		q.Errors = "with"
	}
	if q.Errors != "" && q.Errors != "all" && q.Errors != "with" && q.Errors != "without" {
		return q, errors.New("invalid error filter")
	}
	for key, target := range map[string]*int64{"min_dur": &q.MinDuration, "max_dur": &q.MaxDuration} {
		if s := v.Get(key); s != "" {
			*target, err = strconv.ParseInt(s, 10, 64)
			if err != nil || *target < 0 {
				return q, errors.New("invalid trace duration")
			}
		}
	}
	if q.MaxDuration > 0 && q.MaxDuration < q.MinDuration {
		return q, errors.New("maximum trace duration precedes minimum")
	}
	if s := v.Get("sort"); s != "" {
		if s != "latest" && s != "slowest" && s != "errors" {
			return q, errors.New("invalid sort")
		}
		q.Sort = s
	}
	for _, item := range v["attr"] {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			return q, errors.New("attributes must be key=value")
		}
		q.Attributes[key] = value
	}
	if len(raw) > 16384 || len(q.Attributes) > 16 {
		return q, errors.New("query is too large")
	}
	return q, nil
}

type sourceHealth struct {
	Lag            uint64 `json:"ingestion_lag"`
	Checkpoint     uint64 `json:"checkpoint"`
	CacheAvailable bool   `json:"cache_available"`
	Incomplete     bool   `json:"incomplete"`
	RetentionGap   bool   `json:"retention_gap,omitempty"`
	DroppedSpans   uint64 `json:"dropped_spans,omitempty"`
	BackendError   string `json:"backend_error,omitempty"`
	Kind           string `json:"kind"`
	Notice         string `json:"notice,omitempty"`
	LastSuccess    int64  `json:"last_success_ms"`
	Error          string `json:"error"`
	RetentionKnown bool   `json:"retention_known"`
}
type sourceMetadata struct {
	Schema     int          `json:"schema_version"`
	Source     string       `json:"source"`
	Health     sourceHealth `json:"health"`
	Services   []string     `json:"services"`
	Operations []string     `json:"operations"`
	Attributes []string     `json:"attributes"`
	Historical bool         `json:"historical"`
}
type querySource interface {
	Stamp(context.Context) (sourceStamp, error)
	Visit(context.Context, searchQuery, sourceStamp, func([]phos.Snapshot) error) (bool, error)
	Trace(context.Context, string, sourceStamp) ([]phos.Snapshot, error)
	Health() sourceHealth
	Close() error
}

type searchCoverage struct {
	From          int64  `json:"from_ms"`
	To            int64  `json:"to_ms"`
	Rolling       bool   `json:"rolling"`
	Complete      bool   `json:"complete"`
	Reason        string `json:"reason"`
	Scanned       int    `json:"scanned_traces"`
	Running       bool   `json:"running"`
	SourceLimited bool   `json:"source_limited"`
}
type searchFrame struct {
	Schema      int              `json:"schema_version"`
	Source      string           `json:"source"`
	Epoch       string           `json:"epoch"`
	Query       string           `json:"query"`
	Kind        string           `json:"kind"`
	Base        uint64           `json:"base_seq"`
	Seq         uint64           `json:"seq"`
	Now         int64            `json:"now_ms"`
	Summaries   []traceSummary   `json:"summaries"`
	Removed     []string         `json:"removed"`
	Order       []string         `json:"order"`
	Aggregates  searchAggregates `json:"aggregates"`
	BucketDelta bool             `json:"bucket_delta"`
	Coverage    searchCoverage   `json:"coverage"`
	Health      sourceHealth     `json:"health"`
	Cursor      string           `json:"cursor"`
	Page        int              `json:"page"`
	Pages       int              `json:"pages"`
}
type traceChunk struct {
	Schema   int          `json:"schema_version"`
	Source   string       `json:"source"`
	Epoch    string       `json:"epoch"`
	TraceID  string       `json:"trace_id"`
	Revision string       `json:"revision"`
	Summary  traceSummary `json:"summary"`
	Spans    []wireSpan   `json:"spans"`
	Cursor   string       `json:"cursor"`
	Complete bool         `json:"complete"`
	Reason   string       `json:"reason"`
}
