package jetstream

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/storage"
)

// Keep the original empty and "incomplete" checkpoints readable. Once we
// skip spans, persist the count separately from any confirmed retention gap.
type coverage struct {
	RetentionGap bool   `json:"retention_gap,omitempty"`
	DroppedSpans uint64 `json:"dropped_spans"`
}

func checkpointHealth(cp storage.Checkpoint) (Health, error) {
	var v coverage
	switch cp.Value {
	case "":
	case "incomplete":
		v.RetentionGap = true
	default:
		if err := json.Unmarshal([]byte(cp.Value), &v); err != nil {
			return Health{}, errors.New("invalid JetStream checkpoint")
		}
	}
	return Health{
		Checkpoint: cp.Sequence, RetentionGap: v.RetentionGap, DroppedSpans: v.DroppedSpans,
		Incomplete: v.RetentionGap || v.DroppedSpans > 0,
	}, nil
}

func (h Health) checkpointValue() (string, error) {
	if h.DroppedSpans == 0 {
		if h.RetentionGap {
			return "incomplete", nil
		}
		return "", nil
	}
	raw, err := json.Marshal(coverage{RetentionGap: h.RetentionGap, DroppedSpans: h.DroppedSpans})
	return string(raw), err
}

// A trace limit is permanent for the rejected IDs. Retry the rolled-back
// delivery without them, preserving valid siblings and unrelated traces.
// Even a fully rejected delivery must commit its checkpoint before the ACK.
func (c *Consumer) ingest(ctx context.Context, spans []phos.Snapshot, cp *storage.Checkpoint, h *Health) error {
	for {
		value, err := h.checkpointValue()
		if err != nil {
			return err
		}
		cp.Value = value
		_, err = c.store.Ingest(ctx, storage.Batch{Source: c.source, Spans: spans, Checkpoint: cp})
		var limit *storage.TraceLimitError
		if !errors.As(err, &limit) {
			return err
		}
		kept := limit.RetrySpans(spans)
		if len(kept) == len(spans) {
			return err
		}
		h.DroppedSpans += uint64(len(spans) - len(kept))
		spans = kept
	}
}
