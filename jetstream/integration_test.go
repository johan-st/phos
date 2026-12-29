package jetstream

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/exporter/batch"
	"github.com/johan-st/phos/internal/testserver"
	"github.com/johan-st/phos/storage"
	"github.com/johan-st/phos/storage/sqlite"
	js "github.com/nats-io/nats.go/jetstream"
)

func TestDeliveryAndRecovery(t *testing.T) {
	nc := testserver.NATS(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "archive.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := NewPublisher(ctx, nc, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewPublisher(ctx, nc, "beta")
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewConsumer(ctx, nc, "alpha", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	otherHandle, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer otherHandle.Close()
	if duplicate, e := NewConsumer(ctx, nc, "alpha", otherHandle); !errors.Is(e, storage.ErrWriterBusy) {
		if duplicate != nil {
			duplicate.Close()
		}
		t.Fatal("duplicate consumer", e)
	}
	first := time.Unix(1730000000, 0).UTC()
	span := phos.Snapshot{TraceID: "t", ID: "one", Name: "api:work", TimeStart: first, TimeEnd: first.Add(time.Second)}
	publish := func(p *Publisher, s phos.Snapshot) {
		t.Helper()
		if err := p.WriteBatch(ctx, []phos.Snapshot{s}); err != nil {
			t.Fatal(err)
		}
	}
	next := func() js.Msg {
		t.Helper()
		m, err := c.consumer.Next(js.FetchMaxWait(3 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	publish(p, span)
	m := next()
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	if c.Health().Checkpoint != 1 || c.Health().Incomplete {
		t.Fatal(c.Health())
	}
	firstRev, err := db.Revision(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.cache == nil {
		t.Fatal("cache missing")
	}
	testserver.Eventually(t, func() bool { return c.cache.Get(ctx, "trace", "t", firstRev) != nil })
	// The database committed but the client stopped before acknowledging.
	c.Close()
	if err = m.Nak(); err != nil {
		t.Fatal(err)
	}
	c, err = NewConsumer(ctx, nc, "alpha", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	redelivery := next()
	if err = c.commit(ctx, redelivery); err != nil {
		t.Fatal(err)
	}
	if err = redelivery.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := db.Revision(ctx); r != firstRev {
		t.Fatal("redelivery advanced revision", r)
	}
	publish(other, span)
	span.Failed = true
	publish(p, span)
	update := next()
	if err = c.commit(ctx, update); err != nil {
		t.Fatal(err)
	}
	if err = update.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(); h.Incomplete || h.Checkpoint != 3 {
		t.Fatal("false gap or stale replay", h)
	}
	rev, err := db.Revision(ctx)
	if err != nil || rev.MaxSeq != 2 {
		t.Fatal(rev, err)
	}
	if raw := c.cache.Get(ctx, "trace", "t", storage.Revision{Epoch: rev.Epoch, MaxSeq: 99}); raw != nil {
		t.Fatal("accepted stale cache")
	}
	q := storage.Query{From: first.UnixMilli(), To: first.Add(time.Minute).UnixMilli(), TraceID: "t"}
	page, e := db.Search(ctx, q, rev)
	if e != nil || len(page.Summaries) != 1 || page.Summaries[0].Errors != 1 {
		t.Fatal(page, e)
	}
	// Delete the middle update to simulate retention while the consumer is offline.
	publish(p, span)
	span.Failed = false
	publish(p, span)
	if err = p.source.Stream.DeleteMsg(ctx, 4); err != nil {
		t.Fatal(err)
	}
	m = next()
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err = m.DoubleAck(ctx); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(); !h.Incomplete || !h.RetentionGap || h.Checkpoint != 5 || h.DroppedSpans != 0 {
		t.Fatal("undetected gap", h)
	}
	// Disable both caches. Historical and current reads still come from SQL.
	for _, name := range []string{"PHOS_TRACES", "PHOS_BUCKETS"} {
		if err := p.source.DeleteKeyValue(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	page, e = db.Search(ctx, q, rev)
	if e != nil || page.Total != 1 || page.Summaries[0].Errors != 1 {
		t.Fatal(page, e)
	}
	q.TraceID = ""
	q.Service, q.Operation = "api", "work"
	buckets, err := db.Buckets(ctx, q, rev)
	if err != nil || len(buckets) == 0 || buckets[0].Errors != 1 {
		t.Fatal("missing bucket fallback", err)
	}
	span.Failed = true
	publish(p, span)
	m = next()
	if err = c.commit(ctx, m); err != nil {
		t.Fatal(err)
	}
	testserver.Eventually(t, func() bool { return !c.Health().CacheAvailable })
	if c.Health().Checkpoint != 6 {
		t.Fatal("cache blocked progress")
	}
}

func TestSubjectExpiry(t *testing.T) {
	for _, mode := range []string{"same", "other", "restart"} {
		t.Run(mode, func(t *testing.T) { testSubjectExpiry(t, mode) })
	}
}

func testSubjectExpiry(t *testing.T, mode string) {
	nc := testserver.NATS(t)
	ctx := t.Context()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "idle.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := NewPublisher(ctx, nc, "idle")
	if err != nil {
		t.Fatal(err)
	}
	accept := func(id string, wantGap bool) {
		t.Helper()
		if err := p.WriteBatch(ctx, []phos.Snapshot{{TraceID: "idle", ID: id}}); err != nil {
			t.Fatal(err)
		}
		c, err := NewConsumer(ctx, nc, "idle", db)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		m, err := c.consumer.Next(js.FetchMaxWait(3 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if err = c.commit(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err = m.DoubleAck(ctx); err != nil {
			t.Fatal(err)
		}
		if h := c.Health(); h.Incomplete != wantGap || h.RetentionGap != wantGap {
			t.Fatal("unexpected coverage after expiry", id, h)
		}
	}
	accept("one", false)
	info, err := p.source.Stream.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	expire := func() {
		t.Helper()
		cfg := info.Config
		cfg.MaxAge, cfg.Duplicates = time.Second, 500*time.Millisecond
		if _, err = p.source.JetStream.UpdateStream(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		testserver.Eventually(t, func() bool {
			info, e := p.source.Stream.Info(ctx)
			return e == nil && info.State.Msgs == 0
		})
		if _, err = p.source.JetStream.UpdateStream(ctx, info.Config); err != nil {
			t.Fatal(err)
		}
	}
	expire()
	// An unrelated subject advancing the stream during an idle period is not a gap.
	p, err = NewPublisher(ctx, nc, "idle")
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewPublisher(ctx, nc, "other")
	if err != nil {
		t.Fatal(err)
	}
	if err = other.WriteBatch(ctx, []phos.Snapshot{{ID: "other"}}); err != nil {
		t.Fatal(err)
	}
	accept("two", false)
	cp, err := db.Checkpoint(ctx, "nats:idle")
	if err != nil || cp.Sequence != 3 || cp.Value != "" {
		t.Fatal("persisted false gap", cp, err)
	}
	// A different publisher can own the last unconsumed delivery.
	sender := p
	if mode == "other" {
		sender, err = NewPublisher(ctx, nc, "idle")
		if err != nil {
			t.Fatal(err)
		}
	}
	if err = sender.WriteBatch(ctx, []phos.Snapshot{{ID: "lost"}}); err != nil {
		t.Fatal(err)
	}
	expire()
	if mode == "restart" {
		p, err = NewPublisher(ctx, nc, "idle")
		if err != nil {
			t.Fatal(err)
		}
	}
	accept("three", true)
	accept("four", true)
}

func TestPositionOrderAndGeneration(t *testing.T) {
	nc := testserver.NATS(t)
	ctx := t.Context()
	p, err := NewPublisher(ctx, nc, "positions")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if err = p.WriteBatch(ctx, []phos.Snapshot{{ID: id}}); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a delayed acknowledgment after the next publisher committed.
	if err := p.position.advance(ctx, p.source.JetStream, 1, 0); err != nil {
		t.Fatal(err)
	}
	if seq, _, err := p.position.read(ctx); err != nil || seq != 2 {
		t.Fatalf("position went backwards: %d %v", seq, err)
	}
	if info, err := p.position.stream.Info(ctx); err != nil || info.State.Msgs != 1 {
		t.Fatal("position history grew", info, err)
	}
	if err := p.source.DeleteStream(ctx, StreamName); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewPublisher(ctx, nc, "positions")
	if err != nil {
		t.Fatal(err)
	}
	if seq, _, err := fresh.position.read(ctx); err != nil || seq != 0 {
		t.Fatal("position leaked across stream replacement", seq, err)
	}
	if err = p.WriteBatch(ctx, []phos.Snapshot{{ID: "stale"}}); err == nil {
		t.Fatal("accepted old publisher after replacement")
	}
	if err = fresh.WriteBatch(ctx, []phos.Snapshot{{ID: "new"}}); err != nil {
		t.Fatal(err)
	}
	if seq, _, err := fresh.position.read(ctx); err != nil || seq != 1 {
		t.Fatal("new stream position", seq, err)
	}
	if err = fresh.WriteBatch(ctx, []phos.Snapshot{{ID: "next"}}); err != nil {
		t.Fatal(err)
	}
	if err = p.WriteBatch(ctx, []phos.Snapshot{{ID: "stale"}}); err == nil {
		t.Fatal("old publisher reused matching sequence in a replacement stream")
	}
}

func TestSplitRunAndOutage(t *testing.T) {
	nc := testserver.NATS(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "sink.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p, err := NewPublisher(ctx, nc, "split")
	if err != nil {
		t.Fatal(err)
	}
	p.source.max = 650
	if err = p.WriteBatch(ctx, []phos.Snapshot{{ID: "one", Name: strings.Repeat("x", 1000)}}); !errors.Is(err, storage.ErrLimit) {
		t.Fatal(err)
	}
	c, err := NewConsumer(ctx, nc, "split", db)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err = p.WriteBatch(ctx, []phos.Snapshot{{ID: "one"}, {ID: "two"}}); err != nil {
		t.Fatal(err)
	}
	running, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Run(running) }()
	defer stop()
	testserver.Eventually(t, func() bool { return c.Health().Checkpoint == 2 })
	stop()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r, _ := db.Revision(ctx); r.MaxSeq != 2 {
		t.Fatal("messages not split", r)
	}
	nc.Close()
	exp := batch.NewWithConfig(p, batch.Config{Capacity: 2, BatchSize: 1, WriteTimeout: 100 * time.Millisecond})
	for i := 0; i < 100; i++ {
		exp.Export(phos.Snapshot{ID: "test"})
	}
	if err = exp.Shutdown(ctx); err == nil {
		t.Fatal("outage not reported")
	}
	s := exp.Stats()
	if s.Dropped == 0 || s.Failed == 0 || s.Failed+s.Dropped != 100 {
		t.Fatal(s)
	}
}
