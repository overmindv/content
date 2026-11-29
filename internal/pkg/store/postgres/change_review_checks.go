package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

const (
	reviewCheckIntervalSeconds = 10
	reviewVerificationSeconds  = 30
)

func WithReviewCheckScheduling() StoreOption {
	return func(store *ContentItemStore) { store.scheduleReviews = true }
}

func (s *ContentItemStore) ScheduleOpenReviewChecks(ctx context.Context) error {
	itemID, authorID := uuid.Nil, uuid.Nil
	for {
		batchCTE := pg.CTE(
			"batch",
			pg.StringColumn("id"),
			pg.StringColumn("head_revision_id"),
			pg.StringColumn("content_item_id"),
			pg.StringColumn("author_id"),
		).AS(pg.SELECT(
			contentChangeProposals.ID,
			contentChangeProposals.HeadRevisionID,
			contentChangeProposals.ContentItemID,
			contentChangeProposals.AuthorID,
		).
			FROM(contentChangeProposals).
			WHERE(contentChangeProposals.Status.EQ(openProposalState).
				AND(pg.ROW(contentChangeProposals.ContentItemID, contentChangeProposals.AuthorID).GT(pg.ROW(uuidParam(itemID), uuidParam(authorID))))).
			ORDER_BY(contentChangeProposals.ContentItemID.ASC(), contentChangeProposals.AuthorID.ASC()).LIMIT(128).FOR(pg.UPDATE()))
		proposalRevisionTable := contentChangeProposalRevisions.AS("r")
		scheduledCTE := pg.CTE("scheduled").AS(proposalRevisionTable.UPDATE(proposalRevisionTable.ReviewDueAt).
			SET(statementTime).
			FROM(batchCTE).
			WHERE(proposalRevisionTable.ProposalID.EQ(pg.StringColumn("id").From(batchCTE)).
				AND(proposalRevisionTable.ID.EQ(pg.StringColumn("head_revision_id").From(batchCTE))).
				AND(proposalRevisionTable.ReviewDueAt.IS_NULL())))
		query := pg.WITH(batchCTE, scheduledCTE)(pg.SELECT(pg.StringColumn("content_item_id").From(batchCTE), pg.StringColumn("author_id").From(batchCTE)).
			FROM(batchCTE).
			ORDER_BY(pg.StringColumn("content_item_id").From(batchCTE).DESC(), pg.StringColumn("author_id").From(batchCTE).DESC()).LIMIT(1))
		err := jetQueryRow(ctx, s.db, query).Scan(&itemID, &authorID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func (s *ContentItemStore) ClaimReviewCheck(ctx context.Context) (domain.ReviewCheck, bool, error) {
	var check domain.ReviewCheck
	var topic, owner *string
	var assignees []uuid.UUID
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	dueCTE := pg.CTE("due", pg.StringColumn("proposal_id"), pg.StringColumn("id")).AS(pg.SELECT(proposalRevisionTable.ProposalID, proposalRevisionTable.ID).
		FROM(proposalRevisionTable).
		WHERE(proposalRevisionTable.ReviewDueAt.LT_EQ(statementTime)).
		ORDER_BY(proposalRevisionTable.ReviewDueAt.ASC(), proposalRevisionTable.ProposalID.ASC(), proposalRevisionTable.ID.ASC()).LIMIT(1).FOR(pg.UPDATE().OF(proposalRevisionTable).SKIP_LOCKED()))
	proposalRevisionTable2 := contentChangeProposalRevisions.AS("r")
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	claimedCTE := pg.CTE(
		"claimed",
		pg.StringColumn("proposal_id"),
		pg.StringColumn("id"),
		pg.StringColumn("review_check_token"),
		pg.StringColumn("review_topic_id"),
		pg.TimestampzColumn("review_due_at"),
		pg.StringColumn("author_id"),
		pg.StringColumn("content_item_id"),
		pg.BoolColumn("reviewable"),
	).AS(proposalRevisionTable2.UPDATE(proposalRevisionTable2.ReviewDueAt, proposalRevisionTable2.ReviewCheckToken).
		SET(pg.CASE().WHEN(proposalTable.HeadRevisionID.EQ(proposalRevisionTable2.ID).
			AND(proposalTable.Status.EQ(openProposalState)).
			AND(pg.NOT(proposalTable.InitialPublication).
				OR(currentInitialDraft(proposalTable, itemTable)))).THEN(statementTimeAfter(reviewCheckIntervalSeconds)), uuidParam(uuid.NewString())).
		FROM(dueCTE.
			INNER_JOIN(proposalTable, proposalTable.ID.EQ(pg.StringColumn("proposal_id").From(dueCTE))).
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID))).
		WHERE(proposalRevisionTable2.ProposalID.EQ(pg.StringColumn("proposal_id").From(dueCTE)).
			AND(proposalRevisionTable2.ID.EQ(pg.StringColumn("id").From(dueCTE)))).
		RETURNING(
			proposalRevisionTable2.ProposalID,
			proposalRevisionTable2.ID,
			proposalRevisionTable2.ReviewCheckToken,
			proposalRevisionTable2.ReviewTopicID,
			proposalRevisionTable2.ReviewDueAt,
			proposalTable.AuthorID,
			proposalTable.ContentItemID,
			activeReviewTarget(proposalTable, itemTable).AS("reviewable"),
		))
	candidateTable := claimedCTE.ALIAS("c")
	itemTable2 := contentItems.AS("i")
	assignmentTable := contentChangeReviewAssignments.AS("a")
	query := pg.WITH(dueCTE, claimedCTE)(pg.SELECT(
		pg.StringColumn("proposal_id").From(candidateTable),
		pg.StringColumn("id").From(candidateTable),
		pg.StringColumn("review_check_token").From(candidateTable),
		pg.COALESCE(pg.StringColumn("review_topic_id").From(candidateTable), scalar(pg.SELECT(contentItemTopics.TopicID).
			FROM(contentItemTopics).
			WHERE(contentItemTopics.ContentItemID.EQ(itemTable2.ID)).
			ORDER_BY(contentItemTopics.TopicID.ASC()).LIMIT(1))),
		pg.StringColumn("author_id").From(candidateTable),
		itemTable2.CreatedBy,
		pg.CustomExpression(
			pg.Token("ARRAY("),
			pg.SELECT(assignmentTable.ReviewerID).
				FROM(assignmentTable).
				WHERE(assignmentTable.ProposalID.EQ(pg.StringColumn("proposal_id").From(candidateTable)).
					AND(assignmentTable.RevisionID.EQ(pg.StringColumn("id").From(candidateTable))).
					AND(assignmentTable.RevokedAt.IS_NULL())).
				ORDER_BY(assignmentTable.Slot.ASC()),
			pg.Token(")"),
		),
	).
		FROM(candidateTable.
			INNER_JOIN(itemTable2, itemTable2.ID.EQ(pg.StringColumn("content_item_id").From(candidateTable)))).
		WHERE(pg.TimestampzColumn("review_due_at").From(candidateTable).IS_NOT_NULL().
			AND(pg.BoolColumn("reviewable").From(candidateTable))))
	err := jetQueryRow(ctx, s.db, query).Scan(
		&check.ProposalID, &check.RevisionID, &check.Token, &topic, &check.ProposalAuthorID, &owner, &assignees,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewCheck{}, false, nil
	}
	if err != nil {
		return domain.ReviewCheck{}, false, err
	}
	check.TopicID, check.MaterialOwnerID = stringFromPtr(topic), stringFromPtr(owner)
	check.AssigneeIDs = make([]string, 0, len(assignees))
	for _, id := range assignees {
		check.AssigneeIDs = append(check.AssigneeIDs, id.String())
	}

	return check, true, nil
}

func (s *ContentItemStore) ApplyReviewCheck(ctx context.Context, check domain.ReviewCheck, result domain.ReviewCandidates) error {
	candidates, err := normalizeReviewCandidates(result.RankedIDs)
	if err != nil {
		return err
	}
	eligible := make(map[string]bool, len(result.EligibleIDs))
	for _, id := range result.EligibleIDs {
		eligible[id] = true
	}
	var revoked []string
	for _, id := range check.AssigneeIDs {
		if !eligible[id] {
			revoked = append(revoked, id)
		}
	}

	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		scope, err := lockReviewTarget(ctx, tx, check.ProposalID, check.RevisionID)
		if errors.Is(err, service.ErrInvalidState) || errors.Is(err, service.ErrProposalNotFound) || errors.Is(err, service.ErrRevisionConflict) {
			return nil
		}
		if err != nil {
			return err
		}

		// Запоздавший ответ не должен перезаписать более свежую проверку.
		verify := contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewCheckToken, contentChangeProposalRevisions.ReviewVerifiedUntil).
			SET(pg.NULL, statementTimeAfter(reviewVerificationSeconds)).
			WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(check.ProposalID)).
				AND(contentChangeProposalRevisions.ID.EQ(uuidParam(scope.headID))).
				AND(contentChangeProposalRevisions.ReviewCheckToken.EQ(uuidParam(check.Token))))
		tag, err := jetExec(ctx, tx, verify)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err = pinReviewTopic(ctx, tx, check.ProposalID, scope, check.TopicID); err != nil {
			return err
		}
		if err = revokeAssignments(ctx, tx, check.ProposalID, scope.headID, revoked); err != nil {
			return err
		}

		return fillReviewSlots(ctx, tx, check.ProposalID, scope, candidates)
	})
}

func cancelReviewCheck(ctx context.Context, tx pgx.Tx, proposalID, revisionID string) error {
	stmt := contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewDueAt, contentChangeProposalRevisions.ReviewCheckToken).
		SET(pg.NULL, pg.NULL).
		WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeProposalRevisions.ID.EQ(uuidParam(revisionID))).
			AND(contentChangeProposalRevisions.ReviewDueAt.IS_NOT_NULL().
				OR(contentChangeProposalRevisions.ReviewCheckToken.IS_NOT_NULL())))
	_, err := jetExec(ctx, tx, stmt)

	return err
}
