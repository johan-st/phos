package dashboard

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/johan-st/phos"
	"github.com/johan-st/phos/internal/benchtrace"
)

// This baseline includes the real archive's revision history, summaries and histograms.
func BenchmarkDashboardIngest(b *testing.B) {
	for _, size := range []int{1, benchtrace.TraceSize, 256} {
		b.Run(fmt.Sprintf("spans=%d", size), func(b *testing.B) {
			store, err := openDashboardStore(filepath.Join(b.TempDir(), "archive.db"))
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := store.Close(); err != nil {
					b.Error(err)
				}
			})
			ctx := b.Context()
			benchtrace.Writes(b, size, func(spans []phos.Snapshot) error {
				return store.ingest(ctx, spans, "", "")
			})
			benchtrace.CheckArchive(b, store.backend, b.N*size)
		})
	}
}
