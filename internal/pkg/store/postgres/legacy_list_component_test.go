//go:build component

package postgres

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/overmindv/content/internal/app/content/mapper"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	contentpb "github.com/overmindv/content/pkg/api/content"
	"google.golang.org/protobuf/proto"
)

const (
	legacyOversizedSourceSQL  = "UPDATE content_revisions SET source=repeat('x',3*1024*1024)"
	legacyOversizedHashSQL    = "UPDATE content_revisions SET source_hash=repeat('x',3*1024*1024)"
	legacyOversizedMessageSQL = "UPDATE content_revisions SET message=repeat('x',3*1024*1024)"
)

func TestLegacyListCompatibility(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1, 20, 100} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			store, trace, author := legacyFixture(t, count, "small")
			for _, actor := range []string{author, uuid.NewString()} {
				before := trace.queries.Load()
				items, err := store.List(t.Context(), actor)
				if err != nil || len(items) != count {
					t.Fatal("list:", len(items), err)
				}
				wantQueries := int64(3)
				if count == 0 {
					wantQueries = 1
				}
				if calls := trace.queries.Load() - before; calls != wantQueries {
					t.Error("queries:", calls, "want", wantQueries)
				}
				for i, item := range items {
					if i > 0 && items[i-1].CreatedAt.Before(item.CreatedAt) {
						t.Error("material order changed")
					}
					want, err := store.Get(t.Context(), item.ID, actor)
					if err != nil || !reflect.DeepEqual(item, want) {
						t.Fatal("legacy item differs from Get:", err)
					}
				}
				response := &contentpb.ListContentItemsResponse{
					Items: mapper.ToProtoList(items),
				}
				if proto.Size(response) > service.LegacyContentListMaxBytes {
					t.Error("protobuf exceeded budget")
				}
			}
		})
	}
}

func TestLegacyListLimitsBeforePayload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		count  int
		topics int
		sql    string
	}{
		{
			name:  "count",
			count: 101,
		},
		{
			name:  "source",
			count: 1,
			sql:   legacyOversizedSourceSQL,
		},
		{
			name:  "description",
			count: 1,
			sql:   "UPDATE content_items SET description=repeat('x',3*1024*1024)",
		},
		{
			name:  "title",
			count: 1,
			sql:   "UPDATE content_items SET title=repeat('x',3*1024*1024)",
		},
		{
			name:  "slug",
			count: 100,
			sql: `WITH changed AS (UPDATE content_revisions SET source=repeat('x',12000))
			UPDATE content_items SET slug=id::text||repeat('x',10000)`,
		},
		{
			name:  "source_hash",
			count: 1,
			sql:   legacyOversizedHashSQL,
		},
		{
			name:  "message",
			count: 1,
			sql:   legacyOversizedMessageSQL,
		},
		{
			name:  "outcome",
			count: 1,
			sql:   "UPDATE content_items SET learning_outcomes=ARRAY[repeat('x',3*1024*1024)]",
		},
		{
			name:   "topics",
			count:  1,
			topics: 65537,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, trace, author := legacyFixture(t, tc.count, "small")
			// Короткие INSERT не удерживают snapshot на всю большую fixture.
			for first := 1; first <= tc.topics; first += 4096 {
				if _, err := store.db.Exec(t.Context(), `INSERT INTO content_item_topics(content_item_id,topic_id)
					SELECT c.id,md5('oversized-topic-'||g)::uuid FROM content_items c
					CROSS JOIN generate_series($1::integer,$2::integer) g`, first, min(first+4095, tc.topics)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.sql != "" {
				if _, err := store.db.Exec(t.Context(), tc.sql); err != nil {
					t.Fatal(err)
				}
			}
			assertLegacyDeniedPayload(t, store, legacyItemsQuery(author))
			before := trace.queries.Load()
			items, err := store.List(t.Context(), author)
			if !errors.Is(err, service.ErrLegacyContentListLimit) || items != nil {
				t.Fatal("oversized list was not rejected:", len(items), err)
			}
			if calls := trace.queries.Load() - before; calls != 1 {
				t.Error("queries after root rejection:", calls)
			}
		})
	}
}

func TestLegacyListRelationsBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		count   int
		sql     string
		queries int64
	}{
		{
			name:    "tag_name",
			sql:     "UPDATE tags SET name=repeat('x',3*1024*1024)",
			queries: 2,
		},
		{
			name:    "tag_slug",
			count:   100,
			sql:     "UPDATE tags SET slug=id::text||repeat('x',10000)",
			queries: 2,
		},
		{
			name:    "asset_title",
			sql:     "UPDATE content_assets SET title=repeat('x',3*1024*1024)",
			queries: 3,
		},
		{
			name: "tag_remaining",
			sql: `WITH changed AS (UPDATE content_revisions SET source=repeat('x',1900*1024))
			UPDATE tags SET name=repeat('x',100*1024)`,
			queries: 2,
		},
		{
			name: "asset_remaining",
			sql: `WITH changed AS (UPDATE content_revisions SET source=repeat('x',1900*1024))
			UPDATE content_assets SET title=repeat('x',100*1024)`,
			queries: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, trace, author := legacyFixture(t, max(tc.count, 1), "small")
			if _, err := store.db.Exec(t.Context(), tc.sql); err != nil {
				t.Fatal(err)
			}
			before := trace.queries.Load()
			items, err := store.List(t.Context(), author)
			if !errors.Is(err, service.ErrLegacyContentListLimit) || items != nil {
				t.Fatal("relation budget was ignored:", len(items), err)
			}
			if calls := trace.queries.Load() - before; calls != tc.queries {
				t.Error("queries:", calls, "want", tc.queries)
			}
			remaining := int64(service.LegacyContentListMaxBytes)
			var selected []domain.ContentItem
			_, err = store.readLegacyRows(t.Context(), legacyItemsQuery(author), &remaining, service.ErrLegacyContentListLimit, func(row scanner) error {
				item, scanErr := scanContentItem(row)
				selected = append(selected, item)

				return scanErr
			})
			if err != nil {
				t.Fatal(err)
			}
			ids := make([]string, len(selected))
			for i := range selected {
				ids[i] = selected[i].ID
			}
			if tc.queries == 2 {
				assertLegacyDeniedPayload(t, store, legacyTagsQuery(ids, remaining))
			} else {
				if _, err := store.readLegacyRows(t.Context(), legacyTagsQuery(ids, remaining), &remaining, service.ErrLegacyContentListLimit, func(scanner) error { return nil }); err != nil {
					t.Fatal(err)
				}
				assertLegacyDeniedPayload(t, store, legacyAssetsQuery(selected, remaining))
			}
		})
	}
}

func TestLegacyListExactBudget(t *testing.T) {
	t.Parallel()
	store, _, author := legacyFixture(t, 1, "small")
	for _, query := range []string{
		"DELETE FROM content_tags", "DELETE FROM content_assets", "DELETE FROM content_item_topics",
		"UPDATE content_items SET title='',description='',learning_outcomes='{}'",
		"UPDATE content_revisions SET source_hash='',message=''",
	} {
		if _, err := store.db.Exec(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	var slugBytes int
	if err := store.db.QueryRow(t.Context(), "SELECT octet_length(slug) FROM content_items").Scan(&slugBytes); err != nil {
		t.Fatal(err)
	}
	for _, excess := range []int{0, 1} {
		if _, err := store.db.Exec(t.Context(), "UPDATE content_revisions SET source=repeat('x',$1)",
			service.LegacyContentListMaxBytes-legacyItemBytes-slugBytes+excess); err != nil {
			t.Fatal(err)
		}
		items, err := store.List(t.Context(), author)
		if excess == 0 {
			if err != nil || len(items) != 1 || proto.Size(&contentpb.ListContentItemsResponse{
				Items: mapper.ToProtoList(items),
			}) > service.LegacyContentListMaxBytes {
				t.Fatal("exact budget should fit:", err)
			}
		} else if !errors.Is(err, service.ErrLegacyContentListLimit) || items != nil {
			t.Fatal("one extra byte should fail:", err)
		}
	}
}

func TestLegacyListCanceledContext(t *testing.T) {
	t.Parallel()
	store, _, author := legacyFixture(t, 1, "small")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	items, err := store.List(ctx, author)
	if !errors.Is(err, context.Canceled) || items != nil {
		t.Error("canceled list:", len(items), err)
	}
}

func assertLegacyDeniedPayload(t *testing.T, store *ContentItemStore, query sqlStatement) {
	t.Helper()
	rows, err := jetQuery(t.Context(), store.db, query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("missing denial control row:", rows.Err())
	}
	var allowed bool
	dest := make([]any, len(rows.FieldDescriptions()))
	dest[0] = &allowed
	if err := rows.Scan(dest...); err != nil || allowed {
		t.Fatal("query did not deny payload:", err)
	}
	for _, raw := range rows.RawValues()[2:] {
		if raw != nil {
			t.Fatal("denied query returned payload")
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatal("unexpected control rows:", rows.Err())
	}
}
