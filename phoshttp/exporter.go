// Package phoshttp sends native snapshots to a Phos dashboard running with --receive.
package phoshttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/exporter/batch"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
)

// Sink writes completed spans to the native HTTP endpoint.
type Sink struct {
	endpoint string
	client   http.Client
}

var _ storage.Sink = (*Sink)(nil)

// NewSink accepts a dashboard base URL, optionally including a path prefix.
// Use batch.NewWithConfig with this sink to customize buffering and timeouts.
func NewSink(baseURL string) (*Sink, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("phoshttp: expected an HTTP or HTTPS base URL without credentials, query or fragment")
	}
	return &Sink{endpoint: u.JoinPath(tracejsonl.HTTPPath).String(), client: http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Exporter uses the shared batch queue, delivery statistics and shutdown lifecycle.
type Exporter = batch.Exporter

// NewExporter starts an asynchronous exporter. Call Shutdown when finished.
func NewExporter(baseURL string) (*Exporter, error) {
	sink, err := NewSink(baseURL)
	if err != nil {
		return nil, err
	}
	return batch.New(sink), nil
}

// WriteBatch splits at snapshot boundaries. Only a fully acknowledged
// request counts toward the committed prefix of a failed write.
func (s *Sink) WriteBatch(ctx context.Context, spans []phos.Snapshot) error {
	var body bytes.Buffer
	written := 0
	failed := func(err error) error {
		if written == 0 {
			return err
		}
		return &storage.PartialWriteError{Written: written, Err: err}
	}
	for i, span := range spans {
		if err := ctx.Err(); err != nil {
			return failed(err)
		}
		if !tracejsonl.ValidSpan(span) {
			return failed(fmt.Errorf("phoshttp: invalid span: %w", storage.ErrInvalidBatch))
		}
		line, err := tracejsonl.Marshal(span)
		if err != nil {
			return failed(fmt.Errorf("phoshttp: %w: %w", storage.ErrInvalidBatch, err))
		}
		if len(line)+1 > tracejsonl.MaxBatchBytes {
			return failed(&storage.TraceLimitError{TraceID: span.TraceID, RejectedIDs: []string{span.ID}})
		}
		if body.Len()+len(line)+1 > tracejsonl.MaxBatchBytes || i-written >= tracejsonl.MaxBatchSpans {
			if err := s.send(ctx, body.Bytes()); err != nil {
				return failed(err)
			}
			written = i
			body.Reset()
		}
		body.Write(line)
		body.WriteByte('\n')
	}
	if body.Len() > 0 {
		if err := s.send(ctx, body.Bytes()); err != nil {
			return failed(err)
		}
	}
	return nil
}

func (s *Sink) send(ctx context.Context, data []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("phoshttp: %w: %w", storage.ErrInvalidBatch, err)
	}
	req.Header.Set("Content-Type", tracejsonl.ContentType)
	resp, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("phoshttp: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		var limit tracejsonl.TraceLimit
		if json.NewDecoder(io.LimitReader(resp.Body, tracejsonl.MaxBatchBytes)).Decode(&limit) == nil && limit.TraceID != "" && len(limit.RejectedIDs) > 0 {
			return &storage.TraceLimitError{TraceID: limit.TraceID, RejectedIDs: limit.RejectedIDs}
		}
		return fmt.Errorf("phoshttp: HTTP 413: %w", storage.ErrLimit)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return &temporaryError{status: resp.StatusCode, after: resp.Header.Get("Retry-After")}
	default:
		return fmt.Errorf("phoshttp: HTTP %d: %w", resp.StatusCode, storage.ErrInvalidBatch)
	}
}

type temporaryError struct {
	status int
	after  string
}

func (e *temporaryError) Error() string { return fmt.Sprintf("phoshttp: HTTP %d", e.status) }

func (e *temporaryError) RetryAfter() time.Duration {
	if seconds, err := strconv.ParseUint(e.after, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(e.after); err == nil {
		return time.Until(at)
	}
	return 0
}
