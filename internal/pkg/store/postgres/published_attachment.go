package postgres

import (
	"context"
	"errors"
	"fmt"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

func (s *ContentItemStore) CheckPublishedAttachment(ctx context.Context, ref domain.PublishedAttachmentRef) error {
	var match int
	itemTable := contentItems.AS("i")
	revisionTable := contentRevisions.AS("r")
	assetTable := contentAssets.AS("a")
	query := pg.SELECT(sqlOne).
		FROM(itemTable.
			INNER_JOIN(revisionTable, revisionTable.ID.EQ(itemTable.PublishedRevisionID).
				AND(revisionTable.ContentItemID.EQ(itemTable.ID))).
			INNER_JOIN(assetTable, assetTable.ContentItemID.EQ(itemTable.ID).
				AND(assetTable.RevisionID.EQ(revisionTable.ID)))).
		WHERE(itemTable.ID.EQ(uuidParam(ref.MaterialID)).
			AND(itemTable.Status.EQ(publishedState)).
			AND(pg.NOT(itemTable.ModerationHidden)).
			AND(revisionTable.ID.EQ(uuidParam(ref.RevisionID))).
			AND(assetTable.AssetID.EQ(uuidParam(ref.FileID)))).LIMIT(1)
	err := jetQueryRow(ctx, s.db, query).Scan(&match)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return service.ErrNotFound
	case err != nil:
		return fmt.Errorf("find attachment in the published revision: %w", err)
	default:
		return nil
	}
}
