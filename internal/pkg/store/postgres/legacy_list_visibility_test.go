//go:build component

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/content/internal/pkg/service"
)

func TestLegacyListRevisionVisibility(t *testing.T) {
	t.Parallel()
	const (
		hiddenState   = "hidden"
		wrongRevision = "wrong_revision"
	)
	store, _, author := legacyFixture(t, 1, "published source")
	reader := uuid.NewString()
	var id, published string
	if err := store.db.QueryRow(t.Context(), "SELECT id::text,published_revision_id::text FROM content_items").Scan(&id, &published); err != nil {
		t.Fatal(err)
	}
	draft := uuid.NewString()
	if _, err := store.db.Exec(t.Context(), `INSERT INTO content_revisions(id,content_item_id,revision,format,source,source_hash,created_by)
		VALUES($1,$2,2,'markdown',repeat('x',200000),'draft-hash',$3)`, draft, id, author); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(t.Context(), "UPDATE content_items SET current_revision_id=$1 WHERE id=$2", draft, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(t.Context(), `INSERT INTO content_assets(id,content_item_id,revision_id,asset_id,kind,title)
		VALUES($1,$2,$3,$4,'attachment','draft attachment')`, uuid.NewString(), id, draft, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"draft", "archived", hiddenState, wrongRevision} {
		foreign, revision := uuid.NewString(), uuid.NewString()
		status := state
		if state == hiddenState || state == wrongRevision {
			status = "published"
		}
		if _, err := store.db.Exec(t.Context(), `INSERT INTO content_items(id,type,status,title,slug,created_by,moderation_hidden)
			VALUES($1::uuid,'article',$2,'foreign',$1::uuid::text,$3,$4)`, foreign, status, uuid.NewString(), state == hiddenState); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(t.Context(), `INSERT INTO content_revisions(id,content_item_id,revision,format,source,source_hash)
			VALUES($1,$2,1,'markdown',repeat('x',3*1024*1024),'foreign-hash')`, revision, foreign); err != nil {
			t.Fatal(err)
		}
		if state == wrongRevision {
			revision = published
		}
		if _, err := store.db.Exec(t.Context(), "UPDATE content_items SET current_revision_id=$1,published_revision_id=$1 WHERE id=$2", revision, foreign); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(t.Context(), `INSERT INTO content_assets(id,content_item_id,revision_id,asset_id,kind,title)
			VALUES($1,$2,$3,$4,'attachment',repeat('x',3*1024*1024))`, uuid.NewString(), foreign, published, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
	}
	for _, actor := range []string{reader, author} {
		items, err := store.List(t.Context(), actor)
		if err != nil || len(items) != 1 {
			t.Fatal("visibility changed:", len(items), err)
		}
		want, err := store.Get(t.Context(), id, actor)
		if err != nil || !reflect.DeepEqual(items[0], want) {
			t.Fatal("selected revision differs from Get:", err)
		}
		if actor == reader && (items[0].CurrentRevisionID != published || len(items[0].Assets) != 2 || items[0].CurrentRevision.Source != "published source") {
			t.Error("reader received unpublished data")
		}
		if actor == author && (items[0].CurrentRevisionID != draft || len(items[0].Assets) != 1 || len(items[0].CurrentRevision.Source) != 200000) {
			t.Error("author did not receive current revision")
		}
	}
	if _, err := store.db.Exec(t.Context(), "UPDATE content_revisions SET source=repeat('x',3*1024*1024) WHERE id=$1", draft); err != nil {
		t.Fatal(err)
	}
	if items, err := store.List(t.Context(), reader); err != nil || len(items) != 1 {
		t.Fatal("private oversized draft affected reader:", err)
	}
}

func TestLegacyListAssetLimitPerMaterial(t *testing.T) {
	t.Parallel()
	store, trace, author := legacyFixture(t, 2, "small")
	if _, err := store.db.Exec(t.Context(), `INSERT INTO content_assets(id,content_item_id,revision_id,asset_id,kind,title,position)
		SELECT md5(c.id::text||'-extra-'||g)::uuid,c.id,c.current_revision_id,md5(c.id::text||'-extra-file-'||g)::uuid,
		'attachment','extra',g FROM content_items c CROSS JOIN generate_series(3,40) g`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(t.Context(), "UPDATE content_assets SET title=repeat('x',3*1024*1024) WHERE position=40"); err != nil {
		t.Fatal(err)
	}
	before := trace.queries.Load()
	items, err := store.List(t.Context(), author)
	if err != nil || len(items) != 2 || trace.queries.Load()-before != 3 {
		t.Fatal("batch assets:", err)
	}
	for _, item := range items {
		want, err := store.Get(t.Context(), item.ID, author)
		if err != nil || len(item.Assets) != 32 || !reflect.DeepEqual(item.Assets, want.Assets) {
			t.Fatal("per-material asset limit changed:", err)
		}
	}
}

type cancelLegacyTrace struct {
	cancel context.CancelFunc
}

// Открытый snapshot не должен блокировать подготовку другой пустой fixture.
func TestLegacyFixtureWithActiveSnapshot(t *testing.T) { //nolint:paralleltest // Snapshot не должен мешать online-миграциям соседних тестов.
	store, _, _ := legacyFixture(t, 1, "small")
	tx, err := store.db.BeginTx(t.Context(), pgx.TxOptions{
		IsoLevel: pgx.RepeatableRead,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var count int
	if err := tx.QueryRow(t.Context(), "SELECT count(*) FROM content_items").Scan(&count); err != nil {
		t.Fatal(err)
	}
	other, _, _ := legacyFixture(t, 1, "small")
	if err := other.db.QueryRow(t.Context(), `SELECT count(*) FROM pg_index i
		JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=current_schema() AND i.indisvalid
		AND c.relname IN ('outbox_lease_idx','outbox_material_time_lookup_idx')`).Scan(&count); err != nil || count != 2 {
		t.Fatal("fixture indexes missing or invalid:", count, err)
	}
}

func (s cancelLegacyTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, "legacy_tags") {
		s.cancel()
	}

	return ctx
}

func (cancelLegacyTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestLegacyListCancelBetweenQueries(t *testing.T) {
	t.Parallel()
	store, _, author := legacyFixture(t, 1, "small")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cfg := store.db.Config().Copy()
	cfg.ConnConfig.Tracer = cancelLegacyTrace{cancel}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	items, err := NewContentItemStore(pool).List(ctx, author)
	if !errors.Is(err, context.Canceled) || items != nil {
		t.Error("partial list after cancellation:", len(items), err)
	}
}

func TestLegacyListNullableFields(t *testing.T) {
	t.Parallel()
	for _, missingRevision := range []bool{false, true} {
		t.Run(strconv.FormatBool(missingRevision), func(t *testing.T) {
			t.Parallel()
			store, _, author := legacyFixture(t, 1, "small")
			actor := author
			queries := []string{
				"UPDATE content_items SET updated_by=NULL,estimated_minutes=0,learning_outcomes='{}',published_at=NULL,archived_at=NULL",
				"UPDATE content_revisions SET created_by=NULL,restored_from_revision_id=NULL",
				"DELETE FROM content_item_topics",
			}
			if missingRevision {
				queries = append(queries, "UPDATE content_items SET status='draft',current_revision_id=NULL,published_revision_id=NULL")
			} else {
				queries = append(queries, "UPDATE content_items SET created_by=NULL")
				actor = uuid.NewString()
			}
			for _, query := range queries {
				if _, err := store.db.Exec(t.Context(), query); err != nil {
					t.Fatal(err)
				}
			}
			items, err := store.List(t.Context(), actor)
			if err != nil || len(items) != 1 {
				t.Fatal("nullable list:", len(items), err)
			}
			want, err := store.Get(t.Context(), items[0].ID, actor)
			if err != nil || !reflect.DeepEqual(items[0], want) || items[0].Learning != nil {
				t.Fatal("nullable fields differ from Get:", err)
			}
		})
	}
}

// Большой INSERT удерживает snapshot, мешающий CONCURRENTLY в соседних fixture-схемах.
func TestLegacyListLargeAssetPlan(t *testing.T) { //nolint:paralleltest // Тяжелая fixture выполняется до parallel cases.
	store, _, author := legacyFixture(t, 2, "small")
	addLegacyAssets(t, store, 50000)
	if _, err := store.db.Exec(t.Context(), "ANALYZE content_assets"); err != nil {
		t.Fatal(err)
	}
	items, err := store.List(t.Context(), author)
	if err != nil || len(items) != 2 || len(items[0].Assets) != 32 || len(items[1].Assets) != 32 {
		t.Fatal("large asset list:", err)
	}
	query, args := legacyAssetsQuery(items, service.LegacyContentListMaxBytes).Sql()
	var raw []byte
	if err := store.db.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan legacyAssetPlan
	}
	if err := json.Unmarshal(raw, &plans); err != nil || len(plans) != 1 {
		t.Fatal("invalid asset plan:", err)
	}
	limits := 0
	scans := 0
	readRows := float64(0)
	var visit func(legacyAssetPlan)
	visit = func(plan legacyAssetPlan) {
		if plan.Node == "WindowAgg" {
			t.Error("asset query ranked the complete legacy relation")
		}
		if plan.Node == "Limit" {
			limits++
			if plan.Rows > 32 {
				t.Error("unbounded asset subquery:", plan.Rows)
			}
		}
		if plan.Relation == "content_assets" {
			scans++
			readRows += (plan.Rows + plan.Filtered + plan.Rechecked) * plan.Loops
			if plan.Index != "idx_content_assets_material_revision" {
				t.Error("asset lookup lost ordered revision index:", plan.Index)
			}
		}
		if plan.SortMethod != "" {
			inputRows := float64(0)
			inputs := 0
			for _, child := range plan.Plans {
				if child.Parent == "Outer" {
					inputs++
					inputRows += child.Rows * child.Loops
				}
			}
			if inputs != 1 || inputRows > 64 {
				t.Error("asset sort read too many rows:", inputRows)
			}
		}
		for _, child := range plan.Plans {
			visit(child)
		}
	}
	visit(plans[0].Plan)
	if limits == 0 {
		t.Error("asset plan has no bounded per-material subquery")
	}
	if scans == 0 || readRows > 64 {
		t.Error("asset input scan exceeded returned page:", readRows)
	}
}

type legacyAssetPlan struct {
	Node       string            `json:"Node Type"`
	Parent     string            `json:"Parent Relationship"`
	Rows       float64           `json:"Actual Rows"`
	SortMethod string            `json:"Sort Method"`
	Relation   string            `json:"Relation Name"`
	Index      string            `json:"Index Name"`
	Loops      float64           `json:"Actual Loops"`
	Filtered   float64           `json:"Rows Removed by Filter"`
	Rechecked  float64           `json:"Rows Removed by Index Recheck"`
	Plans      []legacyAssetPlan `json:"Plans"`
}
