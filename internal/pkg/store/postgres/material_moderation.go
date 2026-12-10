package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/pkg/api/activity"
)

func (s *ContentItemStore) GetMaterialModeration(ctx context.Context, id string) (domain.MaterialModeration, error) {
	stmt := pg.SELECT(contentItems.PublishedRevisionID, contentItems.ModerationVersion, contentItems.ModerationHidden).
		FROM(contentItems).
		WHERE(contentItems.ID.EQ(uuidParam(id)).
			AND(contentItems.Status.EQ(publishedState)).
			AND(contentItems.PublishedRevisionID.IS_NOT_NULL()))

	return readModeration(jetQueryRow(ctx, s.db, stmt), id)
}

func readModeration(row scanner, id string) (domain.MaterialModeration, error) {
	value := domain.MaterialModeration{
		MaterialID: id,
	}
	err := row.Scan(&value.PublishedRevisionID, &value.Version, &value.Hidden)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.MaterialModeration{}, service.ErrNotFound
	}
	if err != nil {
		return domain.MaterialModeration{}, err
	}

	return value, nil
}

func (s *ContentItemStore) SetMaterialModeration(ctx context.Context, input domain.SetMaterialModerationInput) (domain.MaterialModeration, error) {
	var value domain.MaterialModeration
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		stmt := pg.SELECT(contentItems.PublishedRevisionID, contentItems.ModerationVersion, contentItems.ModerationHidden).
			FROM(contentItems).
			WHERE(contentItems.ID.EQ(uuidParam(input.MaterialID)).
				AND(contentItems.Status.EQ(publishedState)).
				AND(contentItems.PublishedRevisionID.IS_NOT_NULL())).FOR(pg.UPDATE())
		current, err := readModeration(jetQueryRow(ctx, tx, stmt), input.MaterialID)
		if err != nil {
			return err
		}
		if current.Version != input.Version || current.PublishedRevisionID != input.PublishedRevisionID {
			return service.ErrModerationConflict
		}
		if current.Hidden == input.Hidden {
			return service.ErrInvalidState
		}

		changedCTE := pg.CTE(
			"changed",
			pg.StringColumn("published_revision_id"),
			pg.IntegerColumn("moderation_version"),
			pg.BoolColumn("moderation_hidden"),
		).AS(contentItems.UPDATE(contentItems.ModerationHidden, contentItems.ModerationVersion).
			SET(pg.Bool(input.Hidden), contentItems.ModerationVersion.ADD(sqlOne)).
			WHERE(contentItems.ID.EQ(uuidParam(input.MaterialID))).
			RETURNING(contentItems.PublishedRevisionID, contentItems.ModerationVersion, contentItems.ModerationHidden))
		update := pg.WITH(changedCTE)(contentModerationAudit.INSERT(
			contentModerationAudit.MaterialID,
			contentModerationAudit.Version,
			contentModerationAudit.PublishedRevisionID,
			contentModerationAudit.ActorID,
			contentModerationAudit.Hidden,
			contentModerationAudit.Reason,
		).
			QUERY(pg.SELECT(
				uuidParam(input.MaterialID),
				pg.IntegerColumn("moderation_version").From(changedCTE),
				pg.StringColumn("published_revision_id").From(changedCTE),
				uuidParam(input.ActorID),
				pg.BoolColumn("moderation_hidden").From(changedCTE),
				pg.Text(input.Reason),
			).
				FROM(changedCTE)).
			RETURNING(contentModerationAudit.PublishedRevisionID, contentModerationAudit.Version, contentModerationAudit.Hidden))
		value, err = readModeration(jetQueryRow(ctx, tx, update), input.MaterialID)
		if err != nil {
			return err
		}
		item := domain.ContentItem{
			ID:                  input.MaterialID,
			PublishedRevisionID: value.PublishedRevisionID,
		}
		kind := activity.MaterialWithdrawn
		invalidatedRevisionID := value.PublishedRevisionID
		if !value.Hidden {
			kind = activity.MaterialRestored
			invalidatedRevisionID = ""
			item, err = s.get(ctx, tx, input.MaterialID, "")
			if err != nil {
				return err
			}
		}
		_, err = s.recordMaterialEvent(ctx, tx, item, kind, activity.MaterialState{
			Tombstone:             value.Hidden,
			InvalidatedRevisionID: invalidatedRevisionID,
		})

		return err
	})
	if err != nil {
		return domain.MaterialModeration{}, err
	}

	return value, nil
}
