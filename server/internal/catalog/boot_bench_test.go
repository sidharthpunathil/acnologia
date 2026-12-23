package catalog

import (
	"context"
	"testing"

	"github.com/sidharthpunathil/acnologia/server/internal/store"
)

// BenchmarkBootFresh is the first start: an empty data dir, every migration
// and every built-in provider seeded.
func BenchmarkBootFresh(b *testing.B) {
	b.ReportAllocs()
	ctx := context.Background()
	for b.Loop() {
		st, err := store.Open(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		if err := (&Catalog{Store: st}).Boot(ctx); err != nil {
			b.Fatal(err)
		}
		st.Close()
	}
}

// BenchmarkBootSeeded is every later start: the providers are stored, so
// Boot only checks the backfills and loads the specs.
func BenchmarkBootSeeded(b *testing.B) {
	b.ReportAllocs()
	ctx := context.Background()
	st, err := store.Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()
	if err := (&Catalog{Store: st}).Boot(ctx); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if err := (&Catalog{Store: st}).Boot(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
