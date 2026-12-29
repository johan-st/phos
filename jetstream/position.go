package jetstream

import (
	"context"
	"errors"
	"strconv"

	js "github.com/nats-io/nats.go/jetstream"
)

// Keep one sequence number per archive and stream generation, independent
// of payload expiry and of the optional dashboard caches.
const (
	positionStream = "PHOS_SPAN_HEADS"
	positionPrefix = "phos.heads.v1."
)

type position struct {
	stream  js.Stream
	subject string
}

func openPosition(ctx context.Context, s *stream) (position, error) {
	st, err := s.JetStream.Stream(ctx, positionStream)
	if errors.Is(err, js.ErrStreamNotFound) {
		st, err = s.CreateStream(ctx, js.StreamConfig{
			Name: positionStream, Subjects: []string{positionPrefix + "*.*"},
			Storage: js.FileStorage, Retention: js.LimitsPolicy, MaxMsgsPerSubject: 1,
			Replicas: s.Stream.CachedInfo().Config.Replicas,
		})
		if errors.Is(err, js.ErrStreamNameAlreadyInUse) {
			st, err = s.JetStream.Stream(ctx, positionStream)
		}
	}
	if err != nil {
		return position{}, err
	}
	cfg := st.CachedInfo().Config
	if cfg.Storage != js.FileStorage || cfg.Retention != js.LimitsPolicy || cfg.NoAck ||
		cfg.MaxMsgsPerSubject != 1 || cfg.MaxAge != 0 || cfg.MaxMsgs > 0 || cfg.MaxBytes > 0 || cfg.Discard != js.DiscardOld {
		return position{}, errors.New("PHOS_SPAN_HEADS requires one durable non-expiring position per subject")
	}
	generation := strconv.FormatInt(s.Stream.CachedInfo().Created.UnixNano(), 10)
	return position{st, positionPrefix + generation + "." + s.archive}, nil
}

// The data sequence is the predecessor for Phos-Previous. The position
// stream's own sequence is the compare-and-swap version for concurrent writers.
func (p position) read(ctx context.Context) (sequence, version uint64, err error) {
	m, err := p.stream.GetLastMsgForSubject(ctx, p.subject)
	if errors.Is(err, js.ErrMsgNotFound) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	sequence, err = strconv.ParseUint(string(m.Data), 10, 64)
	if err != nil || sequence == 0 {
		return 0, 0, errors.New("invalid JetStream archive position")
	}
	return sequence, m.Sequence, nil
}

func (p position) advance(ctx context.Context, j js.JetStream, seq, version uint64) error {
	data := strconv.AppendUint(nil, seq, 10)
	for {
		_, err := j.Publish(ctx, p.subject, data, js.WithExpectStream(positionStream), js.WithExpectLastSequencePerSubject(version))
		if !sequenceConflict(err) {
			return err
		}
		// A later publication may have received its acknowledgment first.
		var current uint64
		current, version, err = p.read(ctx)
		if err != nil || current >= seq {
			return err
		}
	}
}

func sequenceConflict(err error) bool {
	var api *js.APIError
	return errors.As(err, &api) && api.ErrorCode == js.JSErrCodeStreamWrongLastSequence
}
