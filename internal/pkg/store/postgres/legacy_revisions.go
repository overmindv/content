package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

// Запас покрывает UUID, формат, номер, timestamp и protobuf framing.
const legacyRevisionBytes = 512

func (s *ContentItemStore) ListRevisions(ctx context.Context, contentItemID, actorID string) ([]domain.ContentRevision, error) {
	remaining := int64(service.LegacyRevisionListMaxBytes)
	revisions := make([]domain.ContentRevision, 0)
	found, err := s.readLegacyRows(ctx, legacyRevisionsQuery(contentItemID, actorID), &remaining,
		service.ErrLegacyRevisionListLimit, func(row scanner) error {
			revision, scanErr := scanContentRevision(row)
			if scanErr != nil {
				return scanErr
			}
			revisions = append(revisions, revision)

			return nil
		})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, service.ErrNotFound
	}

	return revisions, nil
}

func legacyRevisionsQuery(contentItemID, actorID string) pg.Statement {
	owner := pg.EXISTS(pg.SELECT(sqlOne).FROM(contentItems).
		WHERE(contentItems.ID.EQ(uuidParam(contentItemID)).AND(contentItems.CreatedBy.EQ(uuidParam(nullableString(actorID))))))
	data := pg.CTE("legacy_revisions", pg.StringColumn("id"), pg.StringColumn("content_item_id"),
		pg.IntegerColumn("revision"), pg.StringColumn("format"), pg.StringColumn("source"),
		pg.StringColumn("source_hash"), pg.StringColumn("message"), pg.StringColumn("created_by"),
		pg.TimestampzColumn("created_at"), pg.StringColumn("restored_from_revision_id")).AS(pg.SELECT(
		contentRevisions.ID, contentRevisions.ContentItemID, contentRevisions.Revision, contentRevisions.Format,
		contentRevisions.Source, contentRevisions.SourceHash, contentRevisions.Message, contentRevisions.CreatedBy,
		contentRevisions.CreatedAt, contentRevisions.RestoredFromRevisionID,
	).FROM(contentRevisions).WHERE(contentRevisions.ContentItemID.EQ(uuidParam(contentItemID)).AND(owner)).
		ORDER_BY(contentRevisions.Revision.DESC()).FETCH_FIRST(pg.Int(service.LegacyRevisionListMaxItems + 1)).ROWS_ONLY())
	bytes := legacyStringBytes(data, legacyRevisionBytes, "source", "source_hash", "message")

	// Ноль строк означает NotFound; свой материал без ревизий оставляет контрольную строку.
	return legacyBudgetQuery(data, bytes, service.LegacyRevisionListMaxItems, service.LegacyRevisionListMaxBytes, owner,
		pg.IntegerColumn("revision").From(data).DESC())
}
