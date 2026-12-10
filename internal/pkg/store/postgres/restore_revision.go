package postgres

import (
	"context"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/pkg/api/activity"
)

func (s *ContentItemStore) RestorePublishedRevision(ctx context.Context, input domain.RestorePublishedRevisionInput) (domain.ContentRevision, error) {
	var revision domain.ContentRevision
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		item, err := lockOwnedContentItem(ctx, tx, input.ContentItemID, input.ActorID)
		if err != nil {
			return err
		}
		if item.status != domain.ContentStatusPublished || item.hidden {
			return service.ErrInvalidState
		}
		if item.publishedRevisionID != input.ExpectedPublishedID {
			return service.ErrRevisionConflict
		}
		if input.SourceRevisionID == item.publishedRevisionID {
			return service.ErrInvalidState
		}

		var wasPublished bool
		published := pg.SELECT(pg.EXISTS(pg.SELECT(sqlOne).
			FROM(contentCatalogVersions).
			WHERE(contentCatalogVersions.MaterialID.EQ(uuidParam(input.ContentItemID)).
				AND(contentCatalogVersions.RevisionID.EQ(uuidParam(input.SourceRevisionID))).
				AND(pg.NOT(contentCatalogVersions.Tombstone)))))
		if err = jetQueryRow(ctx, tx, published).Scan(&wasPublished); err != nil {
			return err
		}
		if !wasPublished {
			return service.ErrPublishedRevisionNotFound
		}
		if err = validatePublication(ctx, tx, input.ContentItemID, input.SourceRevisionID); err != nil {
			return err
		}
		source := attachmentRevision{
			revisionID: input.SourceRevisionID,
		}
		if err = s.requireAttachmentBindings(ctx, tx, input.ContentItemID, source.revisionID); err != nil {
			return err
		}

		insert := contentRevisions.INSERT(
			contentRevisions.ID,
			contentRevisions.ContentItemID,
			contentRevisions.Revision,
			contentRevisions.Format,
			contentRevisions.Source,
			contentRevisions.SourceHash,
			contentRevisions.CreatedBy,
			contentRevisions.RestoredFromRevisionID,
		).
			QUERY(pg.SELECT(
				uuidParam(uuid.NewString()),
				uuidParam(input.ContentItemID),
				scalar(pg.SELECT(pg.IntExp(pg.MAXi(contentRevisions.Revision)).ADD(sqlOne)).
					FROM(contentRevisions).
					WHERE(contentRevisions.ContentItemID.EQ(uuidParam(input.ContentItemID)))),
				contentRevisions.Format,
				contentRevisions.Source,
				contentRevisions.SourceHash,
				uuidParam(input.ActorID),
				contentRevisions.ID,
			).
				FROM(contentRevisions).
				WHERE(contentRevisions.ContentItemID.EQ(uuidParam(input.ContentItemID)).
					AND(contentRevisions.ID.EQ(uuidParam(input.SourceRevisionID))))).
			RETURNING(
				contentRevisions.ID,
				contentRevisions.ContentItemID,
				contentRevisions.Revision,
				contentRevisions.Format,
				contentRevisions.Source,
				contentRevisions.SourceHash,
				contentRevisions.Message,
				contentRevisions.CreatedBy,
				contentRevisions.CreatedAt,
				contentRevisions.RestoredFromRevisionID,
			)
		revision, err = scanContentRevision(jetQueryRow(ctx, tx, insert))
		if err != nil {
			return err
		}
		if err = s.saveRevisionAttachments(ctx, tx, input.ContentItemID, input.ActorID,
			attachmentRevision{
				revisionID: revision.ID,
			}, source, nil); err != nil {
			return err
		}

		publish := contentItems.UPDATE(
			contentItems.PublishedRevisionID,
			contentItems.CurrentRevisionID,
			contentItems.PublishedAt,
			contentItems.UpdatedAt,
			contentItems.UpdatedBy,
		).
			SET(
				uuidParam(revision.ID),
				pg.CASE().WHEN(contentItems.CurrentRevisionID.EQ(contentItems.PublishedRevisionID)).THEN(uuidParam(revision.ID)).ELSE(contentItems.CurrentRevisionID),
				statementTime,
				statementTime,
				uuidParam(input.ActorID),
			).
			WHERE(contentItems.ID.EQ(uuidParam(input.ContentItemID)))
		if _, err = jetExec(ctx, tx, publish); err != nil {
			return err
		}
		updated, err := s.get(ctx, tx, input.ContentItemID, "")
		if err != nil {
			return err
		}
		if err = s.enqueueContentItem(ctx, tx, eventContentItemUpdated, updated); err != nil {
			return err
		}
		_, err = s.recordMaterialEvent(ctx, tx, updated, activity.MaterialCorrected,
			activity.MaterialState{
				InvalidatedRevisionID: item.publishedRevisionID,
			})
		if err != nil {
			return err
		}

		return s.revokeEditorialRevision(ctx, tx, item.publishedRevisionID)
	})
	if err != nil {
		return domain.ContentRevision{}, err
	}

	return revision, nil
}
