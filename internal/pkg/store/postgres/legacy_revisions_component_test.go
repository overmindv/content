//go:build component

package postgres

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/app/content/mapper"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	contentpb "github.com/overmindv/content/pkg/api/content"
	"google.golang.org/protobuf/proto"
)

func TestLegacyRevisionCompatibility(t *testing.T) {
	t.Parallel()
	for _, count := range []int{0, 1, 20, 100} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			store, trace, id, owner := legacyRevisionFixture(t, count, "# Private history")
			if _, err := store.db.Exec(t.Context(), `UPDATE content_revisions SET created_by=NULL,
				source=source||revision,restored_from_revision_id=CASE WHEN revision>1
				THEN md5(content_item_id::text||'-revision-1')::uuid END`); err != nil {
				t.Fatal(err)
			}
			before := trace.queries.Load()
			got, err := store.ListRevisions(t.Context(), id, owner)
			if err != nil || len(got) != count || trace.queries.Load()-before != 1 {
				t.Fatal("legacy history:", len(got), err)
			}
			rows, err := store.db.Query(t.Context(), `SELECT id,content_item_id,revision,format,source,source_hash,
				message,created_by,created_at,restored_from_revision_id FROM content_revisions
				WHERE content_item_id=$1 ORDER BY revision DESC`, id)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			want := make([]domain.ContentRevision, 0, count)
			for rows.Next() {
				revision, scanErr := scanContentRevision(rows)
				if scanErr != nil {
					t.Fatal(scanErr)
				}
				want = append(want, revision)
			}
			if err := rows.Err(); err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal("history changed source, fields or order:", err)
			}
			if proto.Size(&contentpb.ListContentRevisionsResponse{
				Revisions: mapper.ToProtoRevisions(got),
			}) > service.LegacyRevisionListMaxBytes {
				t.Error("protobuf exceeded budget")
			}
			if got, err := store.ListRevisions(t.Context(), id, uuid.NewString()); !errors.Is(err, service.ErrNotFound) || got != nil {
				t.Fatal("foreign material looked like empty history:", err)
			}
		})
	}
}

func TestLegacyRevisionOwnerAccess(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"draft", "published", "archived", "hidden"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			store, trace, id, owner := legacyRevisionFixture(t, 3, "# Owner only")
			query := "UPDATE content_items SET status=$1"
			args := []any{state}
			if state == "hidden" {
				query, args = "UPDATE content_items SET moderation_hidden=TRUE", nil
			}
			if _, err := store.db.Exec(t.Context(), query, args...); err != nil {
				t.Fatal(err)
			}
			foreignID, foreignRevision := uuid.NewString(), uuid.NewString()
			if _, err := store.db.Exec(t.Context(), `INSERT INTO content_items(id,type,status,title,slug,created_by)
				VALUES($1,'article','published','foreign','foreign',$2)`, foreignID, uuid.NewString()); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.Exec(t.Context(), `INSERT INTO content_revisions
				(id,content_item_id,revision,format,source,source_hash,created_by)
				VALUES($1,$2,1,'markdown',repeat('f',3*1024*1024),'foreign-hash',$3)`, foreignRevision, foreignID, owner); err != nil {
				t.Fatal(err)
			}
			if got, err := store.ListRevisions(t.Context(), foreignID, owner); !errors.Is(err, service.ErrNotFound) || got != nil {
				t.Fatal("revision authorship granted access to foreign material:", err)
			}
			got, err := store.ListRevisions(t.Context(), id, owner)
			if err != nil || len(got) != 3 || got[0].Revision != 3 || got[2].Revision != 1 {
				t.Fatal("owner lost complete history:", err)
			}
			for _, actor := range []string{uuid.NewString(), ""} {
				before := trace.queries.Load()
				got, err := store.ListRevisions(t.Context(), id, actor)
				if !errors.Is(err, service.ErrNotFound) || got != nil || trace.queries.Load()-before != 1 {
					t.Fatal("foreign history was not hidden:", err)
				}
			}
			if got, err := store.ListRevisions(t.Context(), uuid.NewString(), owner); !errors.Is(err, service.ErrNotFound) || got != nil {
				t.Fatal("missing material was not hidden:", err)
			}
			if _, err := store.db.Exec(t.Context(), "UPDATE content_items SET current_revision_id=NULL,published_revision_id=NULL WHERE id=$1", id); err != nil {
				t.Fatal(err)
			}
			if got, err := store.ListRevisions(t.Context(), id, owner); err != nil || len(got) != 3 {
				t.Fatal("revision pointers changed ownership:", err)
			}
			if _, err := store.db.Exec(t.Context(), "UPDATE content_items SET created_by=NULL WHERE id=$1", id); err != nil {
				t.Fatal(err)
			}
			if got, err := store.ListRevisions(t.Context(), id, owner); !errors.Is(err, service.ErrNotFound) || got != nil {
				t.Fatal("revision author was treated as material owner:", err)
			}
		})
	}
}

func TestLegacyRevisionBudgetBeforePayload(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		count int
		sql   string
	}{
		{
			name:  "count",
			count: 101,
		},
		{
			name:  "long_history",
			count: 1000,
		},
		{
			name:  "source",
			count: 1,
			sql:   legacyOversizedSourceSQL,
		},
		{
			name:  "hash",
			count: 1,
			sql:   legacyOversizedHashSQL,
		},
		{
			name:  "message",
			count: 1,
			sql:   legacyOversizedMessageSQL,
		},
		{
			name:  "total_bytes",
			count: 20,
			sql:   "UPDATE content_revisions SET source=repeat('x',128*1024)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, trace, id, owner := legacyRevisionFixture(t, tc.count, "small")
			if tc.sql != "" {
				if _, err := store.db.Exec(t.Context(), tc.sql); err != nil {
					t.Fatal(err)
				}
			}
			assertLegacyDeniedPayload(t, store, legacyRevisionsQuery(id, owner))
			before := trace.queries.Load()
			got, err := store.ListRevisions(t.Context(), id, owner)
			if !errors.Is(err, service.ErrLegacyRevisionListLimit) || got != nil || trace.queries.Load()-before != 1 {
				t.Fatal("history was truncated or loaded beyond budget:", err)
			}
			foreign := uuid.NewString()
			if foreignRevisions, foreignErr := store.ListRevisions(t.Context(), id, foreign); !errors.Is(foreignErr, service.ErrNotFound) || foreignRevisions != nil {
				t.Fatal("budget revealed foreign history:", foreignErr)
			}
			rows, err := jetQuery(t.Context(), store.db, legacyRevisionsQuery(id, foreign))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			if rows.Next() || rows.Err() != nil {
				t.Fatal("foreign query returned a control row or payload:", rows.Err())
			}
		})
	}
}

func TestLegacyRevisionExactByteBudget(t *testing.T) {
	t.Parallel()
	store, _, id, owner := legacyRevisionFixture(t, 1, "small")
	for _, excess := range []string{"", "x"} {
		if _, err := store.db.Exec(t.Context(), `UPDATE content_revisions SET source_hash='',message='',
			source=repeat(chr(1078),$1)||$2`, (service.LegacyRevisionListMaxBytes-legacyRevisionBytes)/2, excess); err != nil {
			t.Fatal(err)
		}
		got, err := store.ListRevisions(t.Context(), id, owner)
		if excess == "" {
			if err != nil || len(got) != 1 || len(got[0].Source) != service.LegacyRevisionListMaxBytes-legacyRevisionBytes {
				t.Fatal("exact UTF-8 byte budget should fit:", err)
			}
			if proto.Size(&contentpb.ListContentRevisionsResponse{
				Revisions: mapper.ToProtoRevisions(got),
			}) > service.LegacyRevisionListMaxBytes {
				t.Error("exact budget exceeded protobuf limit")
			}
		} else if !errors.Is(err, service.ErrLegacyRevisionListLimit) || got != nil {
			t.Fatal("one extra byte should fail:", err)
		}
	}
}

func TestLegacyRevisionContext(t *testing.T) {
	t.Parallel()
	store, _, id, owner := legacyRevisionFixture(t, 1, "small")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := store.ListRevisions(ctx, id, owner); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatal("canceled history returned a partial response:", err)
	}
	locker, err := pgx.ConnectConfig(t.Context(), store.db.Config().ConnConfig.Copy())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = locker.Close(context.Background()) }()
	tx, err := locker.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), "LOCK TABLE content_revisions IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if got, err := store.ListRevisions(ctx, id, owner); !errors.Is(err, context.DeadlineExceeded) || got != nil {
		t.Fatal("blocked history did not honor deadline:", err)
	}
}
