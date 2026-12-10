//go:build component

package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/overmindv/content/internal/pkg/service"
)

func BenchmarkLegacyContentList(b *testing.B) {
	for _, tc := range []struct {
		name    string
		count   int
		assets  int
		analyze bool
		source  string
		reject  bool
	}{
		{
			name:   "1",
			count:  1,
			source: "small",
		},
		{
			name:   "20",
			count:  20,
			source: "small",
		},
		{
			name:   "100",
			count:  100,
			source: "small",
		},
		{
			name:   "too_many",
			count:  101,
			source: "small",
			reject: true,
		},
		{
			name:   "total_bytes",
			count:  20,
			source: strings.Repeat("x", 128<<10),
			reject: true,
		},
		{
			name:   "legacy_source",
			count:  1,
			source: strings.Repeat("x", 4<<20),
			reject: true,
		},
		{
			name:   "many_assets",
			count:  10,
			assets: 10000,
			source: "small",
		},
		{
			name:    "analyzed_assets",
			count:   10,
			assets:  10000,
			source:  "small",
			analyze: true,
		},
	} {
		b.Run(tc.name, func(b *testing.B) {
			store, trace, author := legacyFixture(b, tc.count, tc.source)
			if tc.assets > 0 {
				addLegacyAssets(b, store, tc.assets)
			}
			if tc.analyze {
				if _, err := store.db.Exec(b.Context(), "ANALYZE content_assets"); err != nil {
					b.Fatal(err)
				}
			}
			for range 3 {
				if _, err := store.List(b.Context(), author); err != nil && (!tc.reject || !errors.Is(err, service.ErrLegacyContentListLimit)) {
					b.Fatal(err)
				}
			}
			samples := make([]int64, min(b.N, 10000))
			queries := trace.queries.Load()
			failures := 0
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				start := time.Now()
				_, err := store.List(b.Context(), author)
				if err != nil {
					if !tc.reject || !errors.Is(err, service.ErrLegacyContentListLimit) {
						b.Fatal(err)
					}
					failures++
				}
				samples[i%len(samples)] = time.Since(start).Nanoseconds()
			}
			b.StopTimer()
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(len(samples)-1)/2])/1e6, "p50-ms")
			b.ReportMetric(float64(samples[(len(samples)-1)*95/100])/1e6, "p95-ms")
			b.ReportMetric(float64(trace.queries.Load()-queries)/float64(b.N), "queries/op")
			b.ReportMetric(float64(failures)/float64(b.N), "rejected/op")
		})
	}
}
