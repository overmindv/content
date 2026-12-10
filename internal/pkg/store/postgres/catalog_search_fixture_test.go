//go:build component

package postgres

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

const searchMigration = "202612050001_catalog_title_search.sql"

type searchFixture struct {
	pool   *pgxpool.Pool
	config *pgx.ConnConfig
	schema string
}

func newSearchFixture(tb testing.TB, seed bool) *searchFixture {
	tb.Helper()

	return newSearchFixtureWithOfflineIndexes(tb, seed, false)
}

func newSearchFixtureWithOfflineIndexes(tb testing.TB, seed, offlineIndexes bool) *searchFixture {
	tb.Helper()
	config, err := pgxpool.ParseConfig(os.Getenv("COMPONENT_TEST_DSN"))
	if err != nil || !strings.HasSuffix(config.ConnConfig.Database, "_test") {
		tb.Fatal("COMPONENT_TEST_DSN must point to a dedicated _test database")
	}
	ctx := tb.Context()
	admin, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		tb.Fatal(err)
	}
	schema := "catalog_search_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		admin.Close()
		tb.Fatal(err)
	}
	tb.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, cleanupErr := admin.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); cleanupErr != nil {
			tb.Error(cleanupErr)
		}
		admin.Close()
	})
	config = config.Copy()
	config.MaxConns = 1
	config.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	config.ConnConfig.RuntimeParams["lock_timeout"] = "5s"
	config.ConnConfig.RuntimeParams["statement_timeout"] = "60s"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	f := &searchFixture{
		pool:   pool,
		config: config.ConnConfig,
		schema: schema,
	}
	dir := tb.TempDir()
	destination, err := os.OpenRoot(dir)
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = destination.Close() }()
	files, err := os.ReadDir("../../../../migrations/schema")
	if err != nil {
		tb.Fatal(err)
	}
	for _, file := range files {
		if file.IsDir() || file.Name() == searchMigration {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join("../../../../migrations/schema", file.Name()))
		if readErr != nil {
			tb.Fatal(readErr)
		}
		if offlineIndexes && (file.Name() == "00015_outbox_lease_index.sql" || file.Name() == "00018_material_time_outbox_lookup.sql") {
			// Пустая private-схема не требует online DDL, которое ждет чужие snapshots.
			before := []byte("CREATE INDEX CONCURRENTLY ")
			if bytes.Count(data, before) != 1 {
				tb.Fatal("unexpected fixture index migration:", file.Name())
			}
			data = bytes.Replace(data, before, []byte("CREATE INDEX "), 1)
		}
		if writeErr := destination.WriteFile(file.Name(), data, 0600); writeErr != nil {
			tb.Fatal(writeErr)
		}
	}
	if err = f.migrate(ctx, dir); err != nil {
		tb.Fatal(err)
	}
	if seed {
		data, readErr := os.ReadFile("testdata/catalog_search.sql")
		if readErr != nil {
			tb.Fatal(readErr)
		}
		if _, err = pool.Exec(ctx, string(data)); err != nil {
			tb.Fatal(err)
		}
		for _, table := range []string{"content_items", "content_revisions", "content_item_topics"} {
			if _, err = pool.Exec(ctx, "VACUUM (ANALYZE) "+pgx.Identifier{table}.Sanitize()); err != nil {
				tb.Fatal(err)
			}
		}
	}

	return f
}

func (f *searchFixture) migrate(ctx context.Context, dir string) error {
	db := stdlib.OpenDB(*f.config)
	defer func() { _ = db.Close() }()
	// Baseline пропускает измеряемый индекс, но может содержать более новые миграции.
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS(dir), goose.WithAllowOutofOrder(true))
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)

	return err
}
