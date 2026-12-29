// Package jetstream transports versioned Phos snapshots over NATS JetStream.
// The caller owns the NATS connection. An archive name is a single subject token.
package jetstream

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/tracejsonl"
	"github.com/johan-st/phos/storage"
	"github.com/nats-io/nats.go"
	js "github.com/nats-io/nats.go/jetstream"
)

const (
	StreamName     = "PHOS_SPANS"
	prefix         = "phos.spans.v1."
	previousHeader = "Phos-Previous"
)

var validArchive = regexp.MustCompile("^[a-zA-Z0-9_-]+$")

type stream struct {
	js.JetStream
	js.Stream
	archive    string
	subject    string
	max        int
	generation string
}

func open(ctx context.Context, nc *nats.Conn, archive string) (*stream, error) {
	if !validArchive.MatchString(archive) {
		return nil, errors.New("invalid archive name")
	}
	j, err := js.New(nc)
	if err != nil {
		return nil, err
	}
	st, err := j.Stream(ctx, StreamName)
	if errors.Is(err, js.ErrStreamNotFound) {
		st, err = j.CreateStream(ctx, js.StreamConfig{Name: StreamName, Subjects: []string{prefix + "*"}, Storage: js.FileStorage, Retention: js.LimitsPolicy, MaxAge: 7 * 24 * time.Hour})
		if errors.Is(err, js.ErrStreamNameAlreadyInUse) {
			st, err = j.Stream(ctx, StreamName)
		}
	}
	if err != nil {
		return nil, err
	}
	info, err := st.Info(ctx)
	if err != nil {
		return nil, err
	}
	cfg := info.Config
	if cfg.Storage != js.FileStorage || cfg.Retention != js.LimitsPolicy || cfg.NoAck {
		return nil, errors.New("PHOS_SPANS requires file storage, limits retention and publish acknowledgments")
	}
	limit := int(nc.MaxPayload())
	if cfg.MaxMsgSize > 0 {
		limit = min(limit, int(cfg.MaxMsgSize))
	}
	return &stream{j, st, archive, prefix + archive, limit, info.Created.UTC().Format(time.RFC3339Nano)}, nil
}

type Publisher struct {
	source   *stream
	position position
}

var _ storage.Sink = (*Publisher)(nil)

func NewPublisher(ctx context.Context, nc *nats.Conn, archive string) (*Publisher, error) {
	s, err := open(ctx, nc, archive)
	if err != nil {
		return nil, err
	}
	pos, err := openPosition(ctx, s)
	if err != nil {
		return nil, err
	}
	return &Publisher{source: s, position: pos}, nil
}

// WriteBatch splits at snapshot boundaries. After an acknowledged prefix,
// storage.PartialWriteError identifies where a retry should resume.
func (p *Publisher) WriteBatch(ctx context.Context, spans []phos.Snapshot) (err error) {
	written := 0
	defer func() {
		if err != nil && written > 0 {
			err = &storage.PartialWriteError{Written: written, Err: err}
		}
	}()
	// Leave space for the NATS protocol headers including the maximum sequence.
	limit := p.source.max - 256
	var payload []byte
	flush := func(end int) error {
		acked, err := p.publish(ctx, payload)
		if acked {
			written = end
		}
		return err
	}
	for i, span := range spans {
		if err := ctx.Err(); err != nil {
			return err
		}
		if span.ID == "" {
			return fmt.Errorf("%w: missing span ID", storage.ErrInvalidBatch)
		}
		raw, err := tracejsonl.Marshal(span)
		if err != nil {
			return err
		}
		if len(raw)+1 > limit {
			return fmt.Errorf("%w: snapshot exceeds JetStream payload budget", storage.ErrLimit)
		}
		if len(payload)+len(raw)+1 > limit {
			if err = flush(i); err != nil {
				return err
			}
			payload = nil
		}
		payload = append(append(payload, raw...), '\n')
	}
	if len(payload) == 0 {
		return nil
	}
	return flush(len(spans))
}

// Stream sequences are global. Link each publication to the latest known
// message on this subject, independently of other archives.
func (p *Publisher) publish(ctx context.Context, data []byte) (acked bool, err error) {
	s := p.source
	id := uuid.NewString()
	for attempt := 0; attempt < 32; attempt++ {
		var retained uint64
		last, err := s.Stream.GetLastMsgForSubject(ctx, s.subject)
		if err == nil {
			retained = last.Sequence
		} else if !errors.Is(err, js.ErrMsgNotFound) {
			return false, err
		}
		known, version, err := p.position.read(ctx)
		if err != nil {
			return false, err
		}
		// A replacement stream can already have reached the same sequence.
		// A stale publisher must never advance a different generation's position.
		info, err := s.Stream.Info(ctx)
		if err != nil {
			return false, err
		}
		if info.Created.UTC().Format(time.RFC3339Nano) != s.generation {
			return false, errors.New("JetStream stream replaced, reopen the publisher")
		}
		msg := nats.NewMsg(s.subject)
		msg.Data = data
		msg.Header.Set(previousHeader, strconv.FormatUint(max(known, retained), 10))
		ack, err := s.PublishMsg(ctx, msg, js.WithExpectStream(StreamName), js.WithExpectLastSequencePerSubject(retained), js.WithMsgID(id))
		if err == nil {
			// The payload is durable, even if the separate position update fails.
			return true, p.position.advance(ctx, s.JetStream, ack.Sequence, version)
		}
		if !sequenceConflict(err) {
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	return false, errors.New("JetStream publish contention")
}
