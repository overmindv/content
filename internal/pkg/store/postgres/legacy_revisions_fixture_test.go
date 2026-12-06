//go:build component

package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func legacyRevisionFixture(tb testing.TB, count int, source string) (*ContentItemStore, *legacyTrace, string, string) {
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
	id, owner := uuid.NewString(), uuid.NewString()
	if _, err := pool.Exec(tb.Context(), `INSERT INTO content_items(id,type,status,title,slug,created_by,updated_by)
		VALUES($1,'article','draft','history','legacy-history',$2,$2)`, id, owner); err != nil {
		tb.Fatal(err)
	}
	if _, err := pool.Exec(tb.Context(), `INSERT INTO content_revisions
		(id,content_item_id,revision,format,source,source_hash,message,created_by,created_at)
		SELECT md5($1::text||'-revision-'||g)::uuid,$1::uuid,g,CASE WHEN g%2=0 THEN 'typst' ELSE 'markdown' END,
		$2,'fixture-hash','message '||g,$3,'2026-01-01'::timestamptz+g*interval '1 second'
		FROM generate_series(1,$4::integer) g`, id, source, owner, count); err != nil {
		tb.Fatal(err)
	}
	if count > 0 {
		if _, err := pool.Exec(tb.Context(), `UPDATE content_items SET status='published',
			current_revision_id=md5(id::text||'-revision-'||$1::integer::text)::uuid,
			published_revision_id=md5(id::text||'-revision-1')::uuid,published_at=created_at`, count); err != nil {
			tb.Fatal(err)
		}
	}

	return NewContentItemStore(pool), trace, id, owner
}
