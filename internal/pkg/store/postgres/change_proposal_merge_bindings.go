package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
)

func (s *ContentItemStore) prepareMergeRevision(ctx context.Context, tx pgx.Tx, input domain.MergeChangeProposalInput,
	p proposalMerge, source attachmentRevision) (string, bool, error) {
	var revisionID, headID string
	var expired, ready bool
	candidateTable := contentProposalMergeCandidates.AS("c")
	bindingTable := contentMediaBindings.AS("b")
	getCandidate := pg.SELECT(
		candidateTable.RevisionID,
		candidateTable.HeadRevisionID,
		candidateTable.ExpiresAt.LT_EQ(statementTime),
		bindingTable.DesiredVersion.EQ(sqlOne).
			AND(bindingTable.AppliedVersion.EQ(sqlOne)),
	).
		FROM(candidateTable.
			INNER_JOIN(bindingTable, bindingTable.RevisionID.EQ(candidateTable.RevisionID))).
		WHERE(candidateTable.ProposalID.EQ(uuidParam(input.ProposalID))).FOR(pg.UPDATE().OF(candidateTable))
	err := jetQueryRow(ctx, tx, getCandidate).Scan(&revisionID, &headID, &expired, &ready)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return "", false, err
	case !expired && headID == p.headID && s.manageAttachments:
		return revisionID, ready, nil
	default:
		if err = retireMergeCandidate(ctx, tx, input.ProposalID); err != nil {
			return "", false, err
		}
	}
	var count int
	var fileIDs []string
	assetTable := pg.SELECT(contentAssets.AssetID.AS("asset_id")).
		FROM(contentAssets).
		WHERE(contentAssets.ContentItemID.EQ(uuidParam(p.itemID)).
			AND(uuidParam(nullableString(source.proposalID)).IS_NULL().
				AND(contentAssets.RevisionID.EQ(uuidParam(source.revisionID))).
				OR(contentAssets.ProposalID.EQ(uuidParam(nullableString(source.proposalID))).
					AND(contentAssets.ProposalRevisionID.EQ(uuidParam(source.revisionID)))))).FETCH_FIRST(pg.Int(int64(validator.MaxAssets + 1))).ROWS_ONLY().AsTable("a")
	listFiles := pg.SELECT(pg.COUNT(pg.STAR), pg.ArrayExp[pg.StringExpression](pg.CAST(pg.COALESCE(pg.CustomExpression(
		pg.Token("array_agg("),
		pg.Token("DISTINCT"),
		pg.StringColumn("asset_id").From(assetTable),
		pg.Token("ORDER BY"),
		pg.StringColumn("asset_id").From(assetTable),
		pg.Token(")"),
	), pg.NewEnumValue("{}"))).AS("text[]"))).
		FROM(assetTable)
	err = jetQueryRow(ctx, tx, listFiles).
		Scan(&count, &fileIDs)
	if err != nil {
		return "", false, err
	}
	if err = validator.ValidateAssetCount(count); err != nil {
		return "", false, err
	}
	revisionID = uuid.NewString()
	if len(fileIDs) == 0 {
		return revisionID, true, nil
	}
	if !s.manageAttachments {
		return "", false, service.ErrMediaUnavailable
	}
	bindingCTE := pg.CTE("binding", pg.StringColumn("revision_id")).AS(contentMediaBindings.INSERT(
		contentMediaBindings.RevisionID,
		contentMediaBindings.MaterialID,
		contentMediaBindings.ProposalID,
		contentMediaBindings.ActorUserID,
		contentMediaBindings.InheritFromRevisionID,
		contentMediaBindings.FileIds,
	).
		VALUES(
			uuidParam(revisionID),
			uuidParam(p.itemID),
			uuidParam(input.ProposalID),
			uuidParam(input.ActorID),
			uuidParam(source.revisionID),
			uuidArray(fileIDs),
		).
		RETURNING(contentMediaBindings.RevisionID))
	queue := pg.WITH(bindingCTE)(contentProposalMergeCandidates.INSERT(
		contentProposalMergeCandidates.ProposalID,
		contentProposalMergeCandidates.HeadRevisionID,
		contentProposalMergeCandidates.RevisionID,
	).
		QUERY(pg.SELECT(uuidParam(input.ProposalID), uuidParam(p.headID), pg.StringColumn("revision_id").From(bindingCTE)).
			FROM(bindingCTE)))
	_, err = jetExec(ctx, tx, queue)

	return revisionID, false, err
}

func retireMergeCandidate(ctx context.Context, tx pgx.Tx, proposalID string) error {
	removedCTE := pg.CTE("removed", pg.StringColumn("revision_id")).AS(contentProposalMergeCandidates.DELETE().
		WHERE(contentProposalMergeCandidates.ProposalID.EQ(uuidParam(proposalID))).
		RETURNING(contentProposalMergeCandidates.RevisionID))
	bindingTable := contentMediaBindings.AS("b")
	query := pg.WITH(removedCTE)(bindingTable.UPDATE(
		bindingTable.DesiredVersion,
		bindingTable.FileIds,
		bindingTable.InheritFromRevisionID,
		bindingTable.LeaseToken,
		bindingTable.Attempts,
		bindingTable.NextAttemptAt,
	).
		SET(sqlTwo, pg.NewEnumValue("{}"), pg.NULL, pg.NULL, sqlZero, statementTime).
		FROM(removedCTE).
		WHERE(bindingTable.RevisionID.EQ(pg.StringColumn("revision_id").From(removedCTE)).
			AND(bindingTable.DesiredVersion.EQ(sqlOne))))
	_, err := jetExec(ctx, tx, query)

	return err
}

func promoteMergeBinding(ctx context.Context, tx pgx.Tx, proposalID, revisionID string) error {
	promotedCTE := pg.CTE("promoted", pg.StringColumn("revision_id")).AS(contentProposalMergeCandidates.DELETE().
		WHERE(contentProposalMergeCandidates.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentProposalMergeCandidates.RevisionID.EQ(uuidParam(revisionID)))).
		RETURNING(contentProposalMergeCandidates.RevisionID))
	bindingTable := contentMediaBindings.AS("b")
	query := pg.WITH(promotedCTE)(bindingTable.UPDATE(bindingTable.ProposalID).
		SET(pg.NULL).
		FROM(promotedCTE).
		WHERE(bindingTable.RevisionID.EQ(pg.StringColumn("revision_id").From(promotedCTE))))
	_, err := jetExec(ctx, tx, query)

	return err
}
