package postgres

import (
	"context"
	"strings"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/validator"
)

func draftPhotoIDs(format domain.ContentFormat, source string) ([]string, error) {
	if format != domain.ContentFormatMarkdown || !strings.Contains(source, validator.PhotoBlockLanguage) {
		return nil, nil
	}

	return validator.PublishablePhotoIDs(format, source)
}

func requireRevisionPhotos(ctx context.Context, tx pgx.Tx, itemID string, revision attachmentRevision, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var count int
	query := pg.SELECT(pg.COUNT(pg.DISTINCT(contentAssets.AssetID))).
		FROM(contentAssets).
		WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
			AND(uuidParam(nullableString(revision.proposalID)).IS_NULL().
				AND(contentAssets.RevisionID.EQ(uuidParam(revision.revisionID))).
				OR(contentAssets.ProposalID.EQ(uuidParam(nullableString(revision.proposalID))).
					AND(contentAssets.ProposalRevisionID.EQ(uuidParam(revision.revisionID))))).
			AND(contentAssets.Kind.EQ(pg.NewEnumValue("image"))).
			AND(contentAssets.AssetID.EQ(pg.ANY(uuidArray(ids)))))
	if err := jetQueryRow(ctx, tx, query).Scan(&count); err != nil {
		return err
	}
	if count != len(ids) {
		return validator.Error{Message: "inline photos must reference image attachments from the same revision"}
	}

	return nil
}
