package jetstream

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/postgres"
	"github.com/johan-st/phos/storage/sqlite"
	js "github.com/nats-io/nats.go/jetstream"
)

func TestTraceLimit(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) {
		db, err := sqlite.Open(filepath.Join(t.TempDir(), "archive.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		testTraceLimit(t, db)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn, name := testserver.Postgres(t)
		db, err := postgres.Open(t.Context(), dsn, name)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		testTraceLimit(t, db)
	})
}

func testTraceLimit(t *testing.T, db storage.Store) {
	nc := testserver.NATS(t)
	ctx := t.Context()
	p, err := NewPublisher(ctx, nc, "limit")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewConsumer(ctx, nc, "limit", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Unix(1730000000, 0).UTC()
	span := func(trace, id string) phos.Snapshot {
		return phos.Snapshot{TraceID: trace, ID: id, TimeStart: start, TimeEnd: start.Add(time.Millisecond), Name: "web:work"}
	}
	// Preload one slot short of the limit. The next delivery mixes new
	// IDs, a correction and a different trace reusing a rejected span ID.
	seed := make([]phos.Snapshot, 24999)
	for i := range seed {
		seed[i] = span("large", strconv.Itoa(i))
	}
	before, err := db.Ingest(ctx, storage.Batch{Source: c.source, Spans: seed})
	if err != nil {
		t.Fatal(err)
	}
	correction := seed[0]
	correction.Failed = true
	publish := func(spans ...phos.Snapshot) {
		t.Helper()
		if err := p.WriteBatch(ctx, spans); err != nil {
			t.Fatal(err)
		}
	}
	next := func() js.Msg {
		t.Helper()
		m, e := c.consumer.Next(js.FetchMaxWait(3 * time.Second))
		if e != nil {
			t.Fatal(e)
		}
		return m
	}
	publish(span("large", "last"), span("large", "excess"), span("other", "excess"), correction)
	m := next()
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	after, err := db.Revision(ctx)
	if err != nil || after.MaxSeq != before.MaxSeq+1 {
		t.Fatal(after, err)
	}
	for _, tc := range []struct {
		id        string
		n, failed int
	}{{"large", 25000, 1}, {"other", 1, 0}} {
		page, err := db.Search(ctx, storage.Query{TraceID: tc.id}, after)
		if err != nil || len(page.Summaries) != 1 || page.Summaries[0].Spans != tc.n || page.Summaries[0].Errors != tc.failed {
			t.Fatal("mixed delivery", tc, page, err)
		}
	}
	// Replay after commit but before the broker sees an acknowledgment.
	if err = m.Nak(); err != nil {
		t.Fatal(err)
	}
	if err = c.Close(); err != nil {
		t.Fatal(err)
	}
	c, err = NewConsumer(ctx, nc, "limit", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if h := c.Health(); h.DroppedSpans != 1 || !h.Incomplete || h.RetentionGap {
		t.Fatal("restart", h)
	}
	m = next()
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err = m.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(); h.Checkpoint != 1 || !h.Incomplete || h.RetentionGap || h.DroppedSpans != 1 {
		t.Fatal("redelivery", h)
	}
	// With no free slots, only the checkpoint changes. The next trace
	// must still reach the archive through the real pull loop.
	publish(span("large", "overflow"))
	publish(span("following", "root"))
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(run) }()
	defer func() {
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	testserver.Eventually(t, func() bool { return c.Health().Checkpoint == 3 })
	r, err := db.Revision(ctx)
	if err != nil || r.MaxSeq != after.MaxSeq+1 {
		t.Fatal("unexpected data revision", r, err)
	}
	if got, e := db.Trace(ctx, "following", r); e != nil || len(got) != 1 {
		t.Fatal("stalled consumer", e)
	}
	h, err := SavedHealth(ctx, db, c.source)
	if err != nil || h.Checkpoint != 3 || !h.Incomplete || h.RetentionGap || h.DroppedSpans != 2 {
		t.Fatal("saved coverage", h, err)
	}
}
