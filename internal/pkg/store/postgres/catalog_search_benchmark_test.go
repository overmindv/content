//go:build component

package postgres

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/content/internal/pkg/domain"
)

type searchCase struct {
	name   string
	filter domain.CatalogFilter
	cursor *domain.CatalogCursor
}

const searchFixtureAuthor = "00000000-0000-4000-8000-000000000023"

func searchCases() []searchCase {
	base := domain.CatalogFilter{
		ActorID:  "ffffffff-ffff-4fff-8fff-ffffffffffff",
		PageSize: 20,
	}
	cases := []searchCase{
		{
			name: "rare",
		}, {
			name: "common",
		}, {
			name: "short_hit",
		}, {
			name: "short_miss",
		},
		{
			name: "cyrillic",
		}, {
			name: "topic",
		}, {
			name: "author",
		}, {
			name: "status",
		},
		{
			name: "cursor",
		}, {
			name: "wildcards",
		}, {
			name: "owned_draft",
		},
	}
	terms := []string{"квазикристалл", "алгоритмы", "ал", "zz", "линейная", "квазикристалл",
		"квазикристалл", "квазикристалл", "квазикристалл", "100% a_b", "алгоритмы"}
	for i := range cases {
		cases[i].filter = base
		cases[i].filter.Search = terms[i]
	}
	cases[5].filter.TopicID = "10000000-0000-4000-8000-000000000013"
	cases[6].filter.AuthorID = searchFixtureAuthor
	cases[7].filter.Status = domain.ContentStatusPublished
	cases[8].cursor = &domain.CatalogCursor{
		CreatedAt: time.Date(2026, 1, 1, 7, 0, 0, 0, time.UTC),
		ID:        "20000000-0000-4000-8000-000000050400",
	}
	cases[10].filter.ActorID = searchFixtureAuthor
	cases[10].filter.Status = domain.ContentStatusDraft

	return cases
}

func BenchmarkCatalogSearch(b *testing.B) {
	f := newSearchFixture(b, true)
	store := NewContentItemStore(f.pool, WithOutbox(true, "content.search.benchmark"))
	for _, phase := range []string{"baseline", "gin"} {
		if phase == "gin" {
			if err := f.migrate(b.Context(), "../../../../migrations/schema"); err != nil {
				b.Fatal(err)
			}
			var size int64
			if err := f.pool.QueryRow(b.Context(), "SELECT pg_relation_size('idx_content_items_title_trgm')").Scan(&size); err != nil {
				b.Fatal(err)
			}
			b.Logf("GIN size: %d bytes", size)
		}
		for _, tc := range searchCases() {
			b.Run(phase+"/"+tc.name, func(b *testing.B) {
				for range 12 {
					if _, err := store.ListCatalog(b.Context(), tc.filter, tc.cursor); err != nil {
						b.Fatal(err)
					}
				}
				samples := make([]time.Duration, b.N)
				b.ResetTimer()
				for i := range b.N {
					start := time.Now()
					if _, err := store.ListCatalog(b.Context(), tc.filter, tc.cursor); err != nil {
						b.Fatal(err)
					}
					samples[i] = time.Since(start)
				}
				b.StopTimer()
				reportSearchSamples(b, samples)
				query, args := catalogQuery(tc.filter, tc.cursor)
				logSearchPlan(b, f.pool, query, args)
			})
		}
		b.Run(phase+"/write", func(b *testing.B) { benchmarkSearchWrite(b, store) })
	}
}

type searchPlan struct {
	NodeType string `json:"Node Type"`
	Index    string `json:"Index Name"`
	Hits     int64  `json:"Shared Hit Blocks"`
	Reads    int64  `json:"Shared Read Blocks"`
	Plans    []searchPlan
}

func logSearchPlan(tb testing.TB, pool *pgxpool.Pool, query string, args []any) searchPlan {
	tb.Helper()
	var data []byte
	if err := pool.QueryRow(tb.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&data); err != nil {
		tb.Fatal(err)
	}
	var plans []struct {
		Plan      searchPlan
		Planning  float64 `json:"Planning Time"`
		Execution float64 `json:"Execution Time"`
	}
	if err := json.Unmarshal(data, &plans); err != nil || len(plans) != 1 {
		tb.Fatal("invalid EXPLAIN response", err)
	}
	var indexes []string
	var visit func(searchPlan)
	visit = func(plan searchPlan) {
		if plan.Index != "" {
			indexes = append(indexes, plan.Index)
		}
		for _, child := range plan.Plans {
			visit(child)
		}
	}
	visit(plans[0].Plan)
	tb.Logf("EXPLAIN custom: planning=%.3fms execution=%.3fms hits=%d reads=%d indexes=%v",
		plans[0].Planning, plans[0].Execution, plans[0].Plan.Hits, plans[0].Plan.Reads, indexes)

	return plans[0].Plan
}

func benchmarkSearchWrite(b *testing.B, store *ContentItemStore) {
	samples := make([]time.Duration, b.N)
	b.ResetTimer()
	for i := range b.N {
		start := time.Now()
		item, err := store.Create(b.Context(), searchWriteInput())
		if err != nil {
			b.Fatal(err)
		}
		_, err = store.Update(b.Context(), domain.UpdateContentItemInput{
			ID:          item.ID,
			Type:        item.Type,
			Status:      item.Status,
			Title:       item.Title + " updated",
			Slug:        item.Slug,
			Description: item.Description,
			UpdatedBy:   item.CreatedBy,
			Learning:    item.Learning,
		})
		if err != nil {
			b.Fatal(err)
		}
		samples[i] = time.Since(start)
	}
	b.StopTimer()
	reportSearchSamples(b, samples)
}

func reportSearchSamples(b *testing.B, samples []time.Duration) {
	b.Helper()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	b.ReportMetric(float64(samples[len(samples)/2].Microseconds())/1000, "p50-ms")
	b.ReportMetric(float64(samples[(len(samples)-1)*95/100].Microseconds())/1000, "p95-ms")
}
