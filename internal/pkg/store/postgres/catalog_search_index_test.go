//go:build component

package postgres

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/pressly/goose/v3"
)

func TestCatalogSearchIndex(t *testing.T) {
	t.Parallel()
	// CONCURRENTLY ждет старые snapshots и в других схемах той же тестовой БД.
	testCatalogSearchParity(t)
	testCatalogSearchMigrationRetry(t)
	testCatalogSearchRuntimePrivileges(t)
	testCatalogSearchMigrationDown(t)
}

func testCatalogSearchParity(t *testing.T) {
	t.Helper()
	f := newSearchFixture(t, true)
	store := NewContentItemStore(f.pool)
	cases := searchCases()
	for _, term := range []string{"%", "_", "%%_", "a_b", "abc", `c\d`, "' OR 1=1 --", "несуществующаястрока"} {
		cases = append(cases, searchCase{
			name: term,
			filter: domain.CatalogFilter{
				Search:   term,
				PageSize: 20,
			},
		})
	}
	baseline := make([][]domain.CatalogEntry, len(cases))
	for i, tc := range cases {
		items, err := store.ListCatalog(t.Context(), tc.filter, tc.cursor)
		if err != nil {
			t.Fatal(tc.name, err)
		}
		baseline[i] = items
		assertSearchVisibility(t, f, tc.filter, items)
	}
	if len(baseline[0]) == 0 || len(baseline[1]) != 21 || len(baseline[10]) != 21 {
		t.Fatal("fixture must cover rare matches, pagination and owned drafts")
	}
	if err := f.migrate(t.Context(), "../../../../migrations/schema"); err != nil {
		t.Fatal(err)
	}
	for i, tc := range cases {
		items, err := store.ListCatalog(t.Context(), tc.filter, tc.cursor)
		if err != nil || !reflect.DeepEqual(items, baseline[i]) {
			t.Errorf("%s: index changed catalog entries: %v", tc.name, err)
		}
		assertSearchVisibility(t, f, tc.filter, items)
	}
	first := baseline[1]
	cursor := &domain.CatalogCursor{
		CreatedAt: first[19].CreatedAt,
		ID:        first[19].ID,
	}
	next, err := store.ListCatalog(t.Context(), cases[1].filter, cursor)
	if err != nil || len(next) != 21 || next[0].ID != first[20].ID {
		t.Fatal("cursor skipped the next item", err)
	}
	for _, item := range next {
		for _, previous := range first[:20] {
			if item.ID == previous.ID {
				t.Error("cursor repeated an item")
			}
		}
	}
	assertSearchPlanning(t, f)
	for i, tc := range searchCases()[:4] {
		query, args := catalogQuery(tc.filter, tc.cursor)
		plan := logSearchPlan(t, f.pool, query, args)
		usesGIN := searchPlanUsesGIN(plan)
		if (i == 0 && !usesGIN) || (i >= 2 && usesGIN) {
			t.Error("unexpected GIN plan for", tc.name)
		}
	}
	var indexBytes int64
	if err = f.pool.QueryRow(t.Context(), "SELECT pg_relation_size('idx_content_items_title_trgm')").Scan(&indexBytes); err != nil {
		t.Fatal(err)
	}
	t.Logf("GIN fixture size: %d bytes", indexBytes)
}

func searchPlanUsesGIN(plan searchPlan) bool {
	if plan.Index == "idx_content_items_title_trgm" {
		return true
	}
	for _, child := range plan.Plans {
		if searchPlanUsesGIN(child) {
			return true
		}
	}

	return false
}

func assertSearchVisibility(t *testing.T, f *searchFixture, filter domain.CatalogFilter, items []domain.CatalogEntry) {
	t.Helper()
	for i, item := range items {
		var visible bool
		err := f.pool.QueryRow(t.Context(), `SELECT
		    (status <> 'published' AND created_by::text = $2)
		    OR (status = 'published' AND NOT moderation_hidden AND EXISTS
		        (SELECT 1 FROM content_revisions r WHERE r.id = published_revision_id AND r.content_item_id = content_items.id))
		    FROM content_items WHERE id = $1`, item.ID, filter.ActorID).Scan(&visible)
		if err != nil || !visible {
			t.Error("catalog exposed a hidden item", item.ID, err)
		}
		if i > 0 {
			previous := items[i-1]
			if item.CreatedAt.After(previous.CreatedAt) || (item.CreatedAt.Equal(previous.CreatedAt) && item.ID >= previous.ID) {
				t.Error("catalog order is not descending")
			}
		}
	}
}

func assertSearchPlanning(t *testing.T, f *searchFixture) {
	t.Helper()
	config, err := pgxpool.ParseConfig(f.config.ConnString())
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig = f.config.Copy()
	config.ConnConfig.RuntimeParams["plan_cache_mode"] = "force_generic_plan"
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	store := NewContentItemStore(pool)
	for _, tc := range searchCases()[:3] {
		for range 8 {
			if _, queryErr := store.ListCatalog(t.Context(), tc.filter, tc.cursor); queryErr != nil {
				t.Fatal(queryErr)
			}
		}
		query, _ := catalogQuery(tc.filter, tc.cursor)
		var prepared int
		if err = pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_prepared_statements WHERE statement = $1", query).Scan(&prepared); err != nil || prepared != 0 {
			t.Fatal("substring search must not reuse a generic prepared plan", err)
		}
	}
	filter := domain.CatalogFilter{
		PageSize: 20,
	}
	if _, err = store.ListCatalog(t.Context(), filter, nil); err != nil {
		t.Fatal(err)
	}
	query, _ := catalogQuery(filter, nil)
	var prepared int
	if err = pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_prepared_statements WHERE statement = $1", query).Scan(&prepared); err != nil || prepared != 1 {
		t.Fatal("catalog without search should retain prepared statements", err)
	}
}

func testCatalogSearchMigrationRetry(t *testing.T) {
	t.Helper()
	f := newSearchFixture(t, false)
	ctx := t.Context()
	if err := f.migrate(ctx, "../../../../migrations/schema"); err != nil {
		t.Fatal(err)
	}
	// Повтор после сбоя записи goose version должен проверить уже готовый индекс.
	if _, err := f.pool.Exec(ctx, "DELETE FROM goose_db_version WHERE version_id = 202612050001"); err != nil {
		t.Fatal(err)
	}
	if err := f.migrate(ctx, "../../../../migrations/schema"); err != nil {
		t.Fatal("valid existing index rejected", err)
	}
	if _, err := f.pool.Exec(ctx, "DROP INDEX idx_content_items_title_trgm; CREATE INDEX idx_content_items_title_trgm ON content_items (title); DELETE FROM goose_db_version WHERE version_id = 202612050001"); err != nil {
		t.Fatal(err)
	}
	if err := f.migrate(ctx, "../../../../migrations/schema"); err == nil || !strings.Contains(err.Error(), "unexpected definition") {
		t.Fatal("migration accepted the wrong index", err)
	}
	if _, err := f.pool.Exec(ctx, "DROP INDEX idx_content_items_title_trgm"); err != nil {
		t.Fatal(err)
	}
	createCanceledSearchIndex(t, f)
	if err := f.migrate(ctx, "../../../../migrations/schema"); err == nil || !strings.Contains(err.Error(), "unexpected definition") {
		t.Fatal("migration accepted an invalid index", err)
	}
	var applied bool
	if err := f.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM goose_db_version WHERE version_id = 202612050001 AND is_applied)").Scan(&applied); err != nil || applied {
		t.Fatal("failed migration recorded as applied", err)
	}
	if _, err := f.pool.Exec(ctx, "DROP INDEX CONCURRENTLY idx_content_items_title_trgm"); err != nil {
		t.Fatal(err)
	}
	if err := f.migrate(ctx, "../../../../migrations/schema"); err != nil {
		t.Fatal("retry after removing invalid index failed", err)
	}
}

func createCanceledSearchIndex(t *testing.T, f *searchFixture) {
	t.Helper()
	writer, err := pgx.ConnectConfig(t.Context(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close(context.Background()) }()
	tx, err := writer.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err = tx.Exec(t.Context(), "LOCK content_items IN ROW EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	config := f.config.Copy()
	config.RuntimeParams["lock_timeout"] = "250ms"
	builder, err := pgx.ConnectConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = builder.Close(context.Background()) }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	// Сервер подтверждает отмену до освобождения writer, в отличие от асинхронного CancelRequest.
	_, err = builder.Exec(ctx, "CREATE INDEX CONCURRENTLY idx_content_items_title_trgm ON content_items USING gin (title public.gin_trgm_ops) WHERE title <> ''")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatal("expected concurrent build cancellation", err)
	}
	if err = tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err = f.pool.QueryRow(t.Context(), "SELECT indisvalid FROM pg_index WHERE indexrelid = 'idx_content_items_title_trgm'::regclass").Scan(&valid); err != nil || valid {
		t.Fatal("canceled build must leave an invalid index", err)
	}
}

func testCatalogSearchRuntimePrivileges(t *testing.T) {
	t.Helper()
	f := newSearchFixture(t, false)
	ctx := t.Context()
	role := "catalog_reader_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedRole, schema := pgx.Identifier{role}.Sanitize(), pgx.Identifier{f.schema}.Sanitize()
	if _, err := f.pool.Exec(ctx, "CREATE ROLE "+quotedRole+" NOLOGIN"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := f.pool.Exec(cleanup, "REVOKE ALL ON ALL TABLES IN SCHEMA "+schema+" FROM "+quotedRole+
			"; REVOKE ALL ON SCHEMA "+schema+" FROM "+quotedRole+"; DROP ROLE "+quotedRole)
		if err != nil {
			t.Error(err)
		}
	})
	if _, err := f.pool.Exec(ctx, "GRANT USAGE ON SCHEMA "+schema+" TO "+quotedRole+
		"; GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "+schema+" TO "+quotedRole); err != nil {
		t.Fatal(err)
	}
	if err := f.migrate(ctx, "../../../../migrations/schema"); err != nil {
		t.Fatal(err)
	}
	config := f.pool.Config().Copy()
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET ROLE "+quotedRole)

		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var createDB, createSchema bool
	if err = pool.QueryRow(ctx, "SELECT has_database_privilege(current_database(), 'CREATE'), has_schema_privilege($1, 'CREATE')", f.schema).Scan(&createDB, &createSchema); err != nil || createDB || createSchema {
		t.Fatal("runtime role gained migration privileges", err)
	}
	store := NewContentItemStore(pool, WithOutbox(true, "content.search.test"))
	input := searchWriteInput()
	if _, err = store.Create(ctx, input); err != nil {
		t.Fatal("runtime role cannot create material", err)
	}
	items, err := store.ListCatalog(ctx, domain.CatalogFilter{
		ActorID:  input.CreatedBy,
		Search:   "материал",
		PageSize: 20,
	}, nil)
	if err != nil || len(items) != 1 {
		t.Fatal("runtime role cannot search material", err)
	}
	if _, err = pool.Exec(ctx, "CREATE TABLE forbidden (id int)"); err == nil {
		t.Error("runtime role can create schema objects")
	} else {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Error("unexpected privilege error", err)
		}
	}
}

func searchWriteInput() domain.CreateContentItemInput {
	return domain.CreateContentItemInput{
		Type:      domain.ContentTypeArticle,
		Format:    domain.ContentFormatMarkdown,
		Status:    domain.ContentStatusDraft,
		Title:     "Тестовый материал " + uuid.NewString(),
		Slug:      "catalog-write-" + uuid.NewString(),
		Source:    "# Material",
		CreatedBy: uuid.NewString(),
		Learning: &domain.LearningMetadata{
			EstimatedMinutes: 30,
			LearningOutcomes: []string{"Test outcome"},
			TopicIDs:         []string{uuid.NewString()},
		},
	}
}

func testCatalogSearchMigrationDown(t *testing.T) {
	t.Helper()
	f := newSearchFixture(t, false)
	if err := f.migrate(t.Context(), "../../../../migrations/schema"); err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*f.config)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../../../../migrations/schema"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Down(t.Context()); err != nil {
		t.Fatal(err)
	}
	var index, extension bool
	if err = f.pool.QueryRow(t.Context(), "SELECT to_regclass($1) IS NOT NULL, EXISTS (SELECT 1 FROM pg_extension WHERE extname='pg_trgm')", f.schema+".idx_content_items_title_trgm").Scan(&index, &extension); err != nil || index || !extension {
		t.Fatal("rollback must remove only its index, not the shared extension", err)
	}
}
