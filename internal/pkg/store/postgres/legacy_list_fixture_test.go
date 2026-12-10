//go:build component

package postgres

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type legacyTrace struct {
	queries atomic.Int64
}

func (s *legacyTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	s.queries.Add(1)

	return ctx
}

func (*legacyTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func legacyFixture(tb testing.TB, count int, source string) (*ContentItemStore, *legacyTrace, string) {
	tb.Helper()
	f := newSearchFixtureWithOfflineIndexes(tb, false, true)
	cfg := f.pool.Config().Copy()
	trace := &legacyTrace{}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(tb.Context(), cfg)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(pool.Close)
	author := uuid.NewString()
	queries := []struct {
		sql  string
		args []any
	}{
		{
			sql: `INSERT INTO content_items (id,type,status,title,slug,description,created_by,updated_by,created_at,updated_at,estimated_minutes,learning_outcomes)
			SELECT md5('legacy-item-'||g)::uuid, 'article','published','item '||g,'legacy-'||g,'description',$2,$2,
			'2026-01-01'::timestamptz+g*interval '1 second','2026-01-01'::timestamptz+g*interval '1 second',5,ARRAY['first','second']
			FROM generate_series(1,$1::integer) g`,
			args: []any{count, author},
		},
		{
			sql: `INSERT INTO content_revisions (id,content_item_id,revision,format,source,source_hash,message,created_by,created_at)
			SELECT md5(id::text||'-revision')::uuid,id,1,'markdown',$1,'fixture-hash','message',created_by,created_at FROM content_items`,
			args: []any{source},
		},
		{
			sql: `UPDATE content_items SET current_revision_id=md5(id::text||'-revision')::uuid,
			published_revision_id=md5(id::text||'-revision')::uuid,published_at=created_at`,
		},
		{
			sql: `WITH added AS (INSERT INTO tags(id,name,slug) VALUES
			(md5('legacy-tag-a')::uuid,'alpha','alpha'),(md5('legacy-tag-b')::uuid,'beta','beta') RETURNING id)
			INSERT INTO content_tags(content_item_id,tag_id) SELECT c.id,t.id FROM content_items c CROSS JOIN added t`,
		},
		{
			sql: `INSERT INTO content_assets(id,content_item_id,revision_id,asset_id,kind,title,position,created_at)
			SELECT md5(c.id::text||'-asset-'||g)::uuid,c.id,c.current_revision_id,md5(c.id::text||'-file-'||g)::uuid,
			'attachment','attachment '||g,g,c.created_at FROM content_items c CROSS JOIN generate_series(1,2) g`,
		},
		{
			sql: `INSERT INTO content_item_topics(content_item_id,topic_id)
			SELECT id,md5('legacy-topic')::uuid FROM content_items`,
		},
	}
	for _, query := range queries {
		if _, err := pool.Exec(tb.Context(), query.sql, query.args...); err != nil {
			tb.Fatal(err)
		}
	}

	return NewContentItemStore(pool), trace, author
}

func addLegacyAssets(tb testing.TB, store *ContentItemStore, count int) {
	tb.Helper()
	_, err := store.db.Exec(tb.Context(), `INSERT INTO content_assets(id,content_item_id,revision_id,asset_id,kind,title,position)
		SELECT md5(c.id::text||'-bulk-asset-'||g)::uuid,c.id,c.current_revision_id,md5(c.id::text||'-bulk-file-'||g)::uuid,
		'attachment','extra',g FROM content_items c CROSS JOIN generate_series(3,$1::integer) g`, count)
	if err != nil {
		tb.Fatal(err)
	}
}
