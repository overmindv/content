package postgres

import (
	"context"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
)

func WithManagedAttachments() StoreOption {
	return func(store *ContentItemStore) { store.manageAttachments = true }
}

type attachmentRevision struct {
	revisionID string
	proposalID string
}

func (s *ContentItemStore) saveRevisionAttachments(ctx context.Context, tx pgx.Tx, itemID, actorID string, target, source attachmentRevision, set *domain.AttachmentSet) error {
	if set != nil && len(set.Assets) == 0 || set == nil && source.revisionID == "" {
		return nil
	}
	var materialRevision, proposalRevision any
	if target.proposalID == "" {
		materialRevision = target.revisionID
	} else {
		proposalRevision = target.revisionID
	}
	var inherited string
	if set != nil {
		if err := validator.ValidateAssetCount(len(set.Assets)); err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for _, asset := range set.Assets {
			insert := contentAssets.INSERT(
				contentAssets.ID,
				contentAssets.ContentItemID,
				contentAssets.RevisionID,
				contentAssets.ProposalID,
				contentAssets.ProposalRevisionID,
				contentAssets.AssetID,
				contentAssets.Kind,
				contentAssets.Title,
				contentAssets.Position,
			).
				VALUES(
					randomUUID,
					uuidParam(itemID),
					uuidParam(materialRevision),
					uuidParam(nullableString(target.proposalID)),
					uuidParam(proposalRevision),
					uuidParam(asset.AssetID),
					pg.Text(string(asset.Kind)),
					pg.Text(asset.Title),
					pg.CAST(valueParam(asset.Position)).AS_INTEGER(),
				)
			query, args := insert.Sql()
			batch.Queue(query, args...)
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
	} else {
		inherit := contentAssets.INSERT(
			contentAssets.ID,
			contentAssets.ContentItemID,
			contentAssets.RevisionID,
			contentAssets.ProposalID,
			contentAssets.ProposalRevisionID,
			contentAssets.AssetID,
			contentAssets.Kind,
			contentAssets.Title,
			contentAssets.Position,
		).
			QUERY(pg.SELECT(
				randomUUID,
				uuidParam(itemID),
				uuidParam(materialRevision),
				uuidParam(nullableString(target.proposalID)),
				uuidParam(proposalRevision),
				contentAssets.AssetID,
				contentAssets.Kind,
				contentAssets.Title,
				contentAssets.Position,
			).
				FROM(contentAssets).
				WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
					AND(uuidParam(nullableString(source.proposalID)).IS_NULL().
						AND(contentAssets.RevisionID.EQ(uuidParam(source.revisionID))).
						OR(contentAssets.ProposalID.EQ(uuidParam(nullableString(source.proposalID))).
							AND(contentAssets.ProposalRevisionID.EQ(uuidParam(source.revisionID)))))).
				ORDER_BY(contentAssets.Position.ASC(), contentAssets.ID.ASC()).FETCH_FIRST(pg.Int(int64(validator.MaxAssets + 1))).ROWS_ONLY())
		tag, err := jetExec(ctx, tx, inherit)
		if err != nil {
			return err
		}
		if err = validator.ValidateAssetCount(int(tag.RowsAffected())); err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		inherited = source.revisionID
	}
	if !s.manageAttachments {
		return nil
	}
	queue := contentMediaBindings.INSERT(
		contentMediaBindings.RevisionID,
		contentMediaBindings.MaterialID,
		contentMediaBindings.ProposalID,
		contentMediaBindings.ActorUserID,
		contentMediaBindings.InheritFromRevisionID,
		contentMediaBindings.FileIds,
	).
		QUERY(pg.SELECT(
			uuidParam(target.revisionID),
			uuidParam(itemID),
			uuidParam(nullableString(target.proposalID)),
			uuidParam(actorID),
			uuidParam(nullableString(inherited)),
			pg.CustomExpression(
				pg.Token("array_agg("),
				pg.Token("DISTINCT"),
				contentAssets.AssetID,
				pg.Token("ORDER BY"),
				contentAssets.AssetID,
				pg.Token(")"),
			),
		).
			FROM(contentAssets).
			WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
				AND(uuidParam(nullableString(target.proposalID)).IS_NULL().
					AND(contentAssets.RevisionID.EQ(uuidParam(target.revisionID))).
					OR(contentAssets.ProposalID.EQ(uuidParam(nullableString(target.proposalID))).
						AND(contentAssets.ProposalRevisionID.EQ(uuidParam(target.revisionID)))))))
	_, err := jetExec(ctx, tx, queue)

	return err
}

func (s *ContentItemStore) requireAttachmentBindings(ctx context.Context, tx pgx.Tx, itemID, revisionID string) error {
	if !s.manageAttachments {
		return nil
	}
	var ready bool
	query := pg.SELECT(pg.NOT(pg.EXISTS(pg.SELECT(sqlOne).
		FROM(contentAssets).
		WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
			AND(contentAssets.RevisionID.EQ(uuidParam(revisionID)))))).
		OR(pg.EXISTS(pg.SELECT(sqlOne).
			FROM(contentMediaBindings).
			WHERE(contentMediaBindings.RevisionID.EQ(uuidParam(revisionID)).
				AND(contentMediaBindings.MaterialID.EQ(uuidParam(itemID))).
				AND(contentMediaBindings.DesiredVersion.EQ(sqlOne)).
				AND(contentMediaBindings.AppliedVersion.EQ(sqlOne))))))
	if err := jetQueryRow(ctx, tx, query).Scan(&ready); err != nil {
		return err
	}
	if !ready {
		return service.ErrAttachmentsPending
	}

	return nil
}

func (s *ContentItemStore) retireAttachmentBindings(ctx context.Context, tx pgx.Tx, id string, proposal bool) error {
	if !s.manageAttachments {
		return nil
	}
	binding := contentMediaBindings
	owner := binding.MaterialID
	if proposal {
		owner = binding.ProposalID
	}
	stmt := binding.UPDATE(
		binding.DesiredVersion,
		binding.FileIds,
		binding.InheritFromRevisionID,
		binding.LeaseToken,
		binding.Attempts,
		binding.NextAttemptAt,
	).
		SET(sqlTwo, pg.NewEnumValue("{}"), pg.NULL, pg.NULL, sqlZero, statementTime).
		WHERE(binding.DesiredVersion.EQ(sqlOne).AND(owner.EQ(uuidParam(id))))
	_, err := jetExec(ctx, tx, stmt)

	return err
}

func (s *ContentItemStore) ClaimMediaBinding(ctx context.Context) (domain.MediaBinding, bool, error) {
	var b domain.MediaBinding
	var parent *string
	expiredCTE := pg.CTE("expired", pg.StringColumn("proposal_id")).AS(pg.SELECT(contentProposalMergeCandidates.ProposalID).
		FROM(contentProposalMergeCandidates).
		WHERE(contentProposalMergeCandidates.ExpiresAt.LT_EQ(statementTime)).
		ORDER_BY(contentProposalMergeCandidates.ExpiresAt.ASC(), contentProposalMergeCandidates.ProposalID.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED()))
	candidateTable := contentProposalMergeCandidates.AS("c")
	removedCTE := pg.CTE("removed", pg.StringColumn("revision_id")).AS(candidateTable.DELETE().
		USING(expiredCTE).
		WHERE(candidateTable.ProposalID.EQ(pg.StringColumn("proposal_id").From(expiredCTE))).
		RETURNING(candidateTable.RevisionID))
	bindingTable := contentMediaBindings.AS("b")
	retiredCTE := pg.CTE("retired", pg.StringColumn("revision_id")).AS(bindingTable.UPDATE(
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
			AND(bindingTable.DesiredVersion.EQ(sqlOne))).
		RETURNING(bindingTable.RevisionID))
	dueCTE := pg.CTE("due", pg.StringColumn("revision_id")).AS(pg.SELECT(contentMediaBindings.RevisionID).
		FROM(contentMediaBindings).
		WHERE(contentMediaBindings.AppliedVersion.LT(contentMediaBindings.DesiredVersion).
			AND(contentMediaBindings.NextAttemptAt.LT_EQ(statementTime)).
			AND(pg.NOT(contentMediaBindings.RevisionID.IN(pg.SELECT(pg.StringColumn("revision_id").From(retiredCTE)).
				FROM(retiredCTE))))).
		ORDER_BY(contentMediaBindings.NextAttemptAt.ASC(), contentMediaBindings.RevisionID.ASC()).LIMIT(1).FOR(pg.UPDATE().SKIP_LOCKED()))
	bindingTable2 := contentMediaBindings.AS("b")
	query := pg.WITH(expiredCTE, removedCTE, retiredCTE, dueCTE)(bindingTable2.UPDATE(bindingTable2.LeaseToken, bindingTable2.NextAttemptAt, bindingTable2.Attempts).
		SET(
			uuidParam(uuid.NewString()),
			statementTimeAfter(10),
			pg.IntExp(pg.LEAST(bindingTable2.Attempts, pg.RawInt("1000000"))).ADD(sqlOne),
		).
		FROM(dueCTE).
		WHERE(bindingTable2.RevisionID.EQ(pg.StringColumn("revision_id").From(dueCTE))).
		RETURNING(
			bindingTable2.MaterialID,
			bindingTable2.RevisionID,
			bindingTable2.ActorUserID,
			pg.ArrayExp[pg.StringExpression](pg.CAST(bindingTable2.FileIds).AS("text[]")),
			bindingTable2.InheritFromRevisionID,
			bindingTable2.DesiredVersion,
			bindingTable2.LeaseToken,
			bindingTable2.Attempts,
		))
	err := jetQueryRow(ctx, s.db, query).Scan(&b.MaterialID, &b.RevisionID, &b.ActorID, &b.FileIDs,
		&parent, &b.Version, &b.Token, &b.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.MediaBinding{}, false, nil
	}
	if err != nil {
		return domain.MediaBinding{}, false, err
	}
	b.InheritFromRevisionID = stringFromPtr(parent)

	return b, true, nil
}

func (s *ContentItemStore) FinishMediaBinding(ctx context.Context, b domain.MediaBinding, retryAfter time.Duration) error {
	query := contentMediaBindings.UPDATE(contentMediaBindings.LeaseToken, contentMediaBindings.AppliedVersion, contentMediaBindings.NextAttemptAt).
		SET(
			pg.NULL,
			pg.CASE().WHEN(pg.CAST(valueParam(int(retryAfter/time.Second))).AS_INTEGER().EQ(sqlZero)).THEN(contentMediaBindings.DesiredVersion).ELSE(contentMediaBindings.AppliedVersion),
			statementTimeAfter(int(retryAfter/time.Second)),
		).
		WHERE(contentMediaBindings.RevisionID.EQ(uuidParam(b.RevisionID)).
			AND(contentMediaBindings.LeaseToken.EQ(uuidParam(b.Token))).
			AND(contentMediaBindings.DesiredVersion.EQ(pg.CAST(valueParam(b.Version)).AS_SMALLINT())))
	_, err := jetExec(ctx, s.db, query)

	return err
}
