package postgres

import (
	"context"
	"math"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

func (s *ContentItemStore) ListRevisionHistory(ctx context.Context, input domain.RevisionHistoryInput) ([]domain.RevisionSummary, error) {
	before := int64(input.BeforeRevision)
	if before == 0 {
		before = int64(math.MaxInt32) + 1
	}
	itemTable := contentItems.AS("i")
	rPage := pg.LATERAL(pg.SELECT(
		contentRevisions.ID.AS("id"),
		contentRevisions.Revision.AS("revision"),
		contentRevisions.Format.AS("format"),
		pg.LEFT(contentRevisions.Message, pg.RawInt("256")).AS("message"),
		contentRevisions.CreatedBy.AS("created_by"),
		contentRevisions.CreatedAt.AS("created_at"),
		contentRevisions.RestoredFromRevisionID.AS("restored_from_revision_id"),
	).
		FROM(contentRevisions).
		WHERE(contentRevisions.ContentItemID.EQ(itemTable.ID).
			AND(contentRevisions.Revision.LT(pg.Int64(before)))).
		ORDER_BY(contentRevisions.Revision.DESC()).FETCH_FIRST(pg.Int(int64(input.PageSize + 1))).ROWS_ONLY()).AS("r")
	query := pg.SELECT(
		pg.StringColumn("id").From(rPage),
		pg.IntegerColumn("revision").From(rPage),
		pg.StringColumn("format").From(rPage),
		pg.StringColumn("message").From(rPage),
		pg.StringColumn("created_by").From(rPage),
		pg.TimestampzColumn("created_at").From(rPage),
		pg.StringColumn("restored_from_revision_id").From(rPage),
	).
		FROM(itemTable.
			LEFT_JOIN(rPage, sqlTrue)).
		WHERE(itemTable.ID.EQ(uuidParam(input.ContentItemID)).
			AND(itemTable.CreatedBy.EQ(uuidParam(nullableString(input.ActorID))))).
		ORDER_BY(pg.IntegerColumn("revision").From(rPage).DESC())
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var revisions []domain.RevisionSummary
	found := false
	for rows.Next() {
		found = true
		var id, format, message, author, restoredFrom *string
		var number *int32
		var createdAt *time.Time
		if scanErr := rows.Scan(&id, &number, &format, &message, &author, &createdAt, &restoredFrom); scanErr != nil {
			return nil, scanErr
		}
		if id != nil {
			revisions = append(revisions, domain.RevisionSummary{
				ID:                     *id,
				Revision:               *number,
				Format:                 domain.ContentFormat(*format),
				Message:                *message,
				CreatedBy:              stringFromPtr(author),
				CreatedAt:              *createdAt,
				RestoredFromRevisionID: stringFromPtr(restoredFrom),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, service.ErrNotFound
	}

	return revisions, nil
}
