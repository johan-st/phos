package storage

const DurationBinCount = 20

// Page contains a slice of the sorted matching traces and the total matching count.
type Page struct {
	Summaries []Summary
	Total     int
}

// Query selects spans in [From, To) in Unix milliseconds. Duration filters
// apply to the entire trace and exclude unknown durations when set.
// Service matches the local name across namespaces. ServiceNamespace restricts
// the same span to an exact OpenTelemetry service.namespace.
// Offset and Limit page the sorted summaries.
// A zero To selects all history from From, or the last Window milliseconds
// if Window is positive. Pin explicit bounds for repeatable live pagination.
type Query struct {
	Offset, Limit                                   int
	From, To, Window                                int64
	Text, Service, Operation, TraceID, Errors, Sort string
	ServiceNamespace                                string
	MinDuration, MaxDuration                        int64
	Attributes                                      map[string]string
}

// Revision identifies a committed view of one archive.
type Revision struct {
	Epoch  string
	MaxSeq int64
}

type Summary struct {
	TraceID          string  `json:"trace_id"`
	Name             string  `json:"name"`
	Service          string  `json:"service"`
	ServiceNamespace string  `json:"service_namespace,omitempty"`
	Operation        string  `json:"operation"`
	Start            float64 `json:"start_ms"`
	End              float64 `json:"end_ms"`
	Duration         float64 `json:"duration_ms"`
	UnknownDuration  bool    `json:"unknown_duration,omitempty"`
	Spans            int     `json:"span_count"`
	Events           int     `json:"event_count"`
	Errors           int     `json:"error_count"`
	RootStatus       string  `json:"root_status"`
	Incomplete       bool    `json:"incomplete"`
}

type Bucket struct {
	From            int64                 `json:"from_ms"`
	To              int64                 `json:"to_ms"`
	Spans           int                   `json:"spans"`
	Errors          int                   `json:"errors"`
	DurationCounts  [DurationBinCount]int `json:"duration_counts"`
	UnknownDuration int                   `json:"unknown_duration"`
	Stats           *BucketStats          `json:"stats,omitempty"`
}

type BucketStats struct {
	Services   Facet   `json:"services"`
	Operations Facet   `json:"operations"`
	Samples    int64   `json:"samples"`
	P50        float64 `json:"p50_ms"`
	P95        float64 `json:"p95_ms"`
	P99        float64 `json:"p99_ms"`
}

type LatencyBucket struct {
	To    float64 `json:"to_ms"`
	Count int64   `json:"count"`
}

type FacetValue struct {
	Value            string `json:"value"`
	Count            int    `json:"count"`
	ServiceNamespace string `json:"service_namespace,omitempty"`
}

type Facet struct {
	Values []FacetValue `json:"values"`
	Other  int          `json:"other"`
}

type Aggregates struct {
	BucketVersion   int                       `json:"bucket_version"`
	BucketWidth     int64                     `json:"bucket_width_ms"`
	DurationBounds  [DurationBinCount]float64 `json:"duration_bounds_ms"`
	HeatmapMax      int                       `json:"heatmap_max"`
	UnknownDuration int                       `json:"unknown_duration"`
	Services        Facet                     `json:"services"`
	Operations      Facet                     `json:"operations"`
	Traces          int                       `json:"traces"`
	Spans           int                       `json:"spans"`
	Errors          int                       `json:"errors"`
	ErrorTraces     int                       `json:"error_traces"`
	P50             float64                   `json:"p50_ms"`
	P95             float64                   `json:"p95_ms"`
	Buckets         []Bucket                  `json:"buckets"`
	Latency         []LatencyBucket           `json:"latency"`
}
