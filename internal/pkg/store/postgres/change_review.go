package postgres

import (
	"context"
	"errors"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
)

type reviewScope struct {
	status domain.ChangeProposalStatus
	headID string
	author string
	owner  string
	itemID string
}

func loadReviewScope(ctx context.Context, q queryer, actor domain.ReviewActor, lock bool) (reviewScope, error) {
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")

	query := pg.SELECT(
		proposalTable.Status,
		proposalTable.HeadRevisionID,
		proposalTable.AuthorID,
		itemTable.CreatedBy,
		proposalTable.ContentItemID,
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID))).
		WHERE(proposalTable.ID.EQ(uuidParam(actor.ProposalID)).
			AND(proposalReader(proposalTable, itemTable, actor.ActorID)))
	if lock {
		query.FOR(pg.UPDATE().OF(proposalTable))
	}

	return scanReviewScope(jetQueryRow(ctx, q, query))
}

func scanReviewScope(row scanner) (reviewScope, error) {
	var scope reviewScope
	var owner *string
	err := row.Scan(&scope.status, &scope.headID, &scope.author, &owner, &scope.itemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return reviewScope{}, service.ErrProposalNotFound
	}
	if err != nil {
		return reviewScope{}, err
	}
	scope.owner = stringFromPtr(owner)

	return scope, nil
}

func writeReview[T any](ctx context.Context, store *ContentItemStore, actor domain.ReviewActor, write func(pgx.Tx, reviewScope) (T, error)) (T, error) {
	var value T
	err := pgx.BeginFunc(ctx, store.db, func(tx pgx.Tx) error {
		scope, err := loadReviewScope(ctx, tx, actor, true)
		if err != nil {
			return err
		}
		if scope.status != domain.ChangeProposalOpen {
			return service.ErrInvalidState
		}
		if actor.ActorID != scope.author && actor.ActorID != scope.owner {
			// Отзыв назначения мог завершиться, пока запрос ждал блокировку предложения.
			if accessErr := requireActiveReviewer(ctx, tx, actor, scope.headID); accessErr != nil {
				return accessErr
			}
		}
		value, err = write(tx, scope)

		return err
	})
	if err != nil {
		var zero T

		return zero, err
	}

	return value, nil
}

func (s *ContentItemStore) SubmitReviewDecision(ctx context.Context, input domain.SubmitReviewDecisionInput) (domain.ReviewDecision, error) {
	return writeReview(ctx, s, input.ReviewActor, func(tx pgx.Tx, scope reviewScope) (domain.ReviewDecision, error) {
		if input.ActorID == scope.author {
			return domain.ReviewDecision{}, service.ErrReviewNotAllowed
		}
		if input.RevisionID != scope.headID {
			return domain.ReviewDecision{}, service.ErrRevisionConflict
		}
		var decision domain.ReviewDecision
		votedCTE := pg.CTE(
			"voted",
			pg.StringColumn("reviewer_id"),
			pg.IntegerColumn("slot"),
			pg.StringColumn("decision"),
			pg.StringColumn("reason"),
			pg.TimestampzColumn("decided_at"),
		).AS(contentChangeReviewAssignments.UPDATE(contentChangeReviewAssignments.Decision, contentChangeReviewAssignments.Reason, contentChangeReviewAssignments.DecidedAt).
			SET(pg.Text(string(input.Decision)), pg.Text(input.Reason), pg.NOW()).
			WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(input.ProposalID)).
				AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(input.RevisionID))).
				AND(contentChangeReviewAssignments.ReviewerID.EQ(uuidParam(input.ActorID))).
				AND(contentChangeReviewAssignments.RevokedAt.IS_NULL()).
				AND(contentChangeReviewAssignments.Decision.IS_NULL()).
				AND(pg.EXISTS(pg.SELECT(sqlOne).
					FROM(contentChangeProposalRevisions).
					WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
						AND(contentChangeProposalRevisions.ID.EQ(uuidParam(input.RevisionID))).
						AND(contentChangeProposalRevisions.ReviewVerifiedUntil.GT(statementTime)))))).
			RETURNING(
				contentChangeReviewAssignments.ReviewerID,
				contentChangeReviewAssignments.Slot,
				contentChangeReviewAssignments.Decision,
				contentChangeReviewAssignments.Reason,
				contentChangeReviewAssignments.DecidedAt,
			))
		otherTable := contentChangeReviewAssignments.AS("other")
		scheduledCTE := pg.CTE("scheduled").AS(contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewDueAt, contentChangeProposalRevisions.ReviewCheckToken).
			SET(pg.LEAST(contentChangeProposalRevisions.ReviewDueAt, statementTime), pg.NULL).
			WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
				AND(contentChangeProposalRevisions.ID.EQ(uuidParam(input.RevisionID))).
				AND(contentChangeProposalRevisions.ReviewDueAt.IS_NOT_NULL()).
				AND(pg.EXISTS(pg.SELECT(sqlOne).
					FROM(votedCTE.
						INNER_JOIN(otherTable, otherTable.ProposalID.EQ(uuidParam(input.ProposalID)).
							AND(otherTable.RevisionID.EQ(uuidParam(input.RevisionID))))).
					WHERE(pg.IntegerColumn("slot").From(votedCTE).IN(sqlOne, sqlTwo).
						AND(otherTable.Slot.IN(sqlOne, sqlTwo)).
						AND(otherTable.ReviewerID.NOT_EQ(pg.StringColumn("reviewer_id").From(votedCTE))).
						AND(otherTable.RevokedAt.IS_NULL()).
						AND(otherTable.Decision.NOT_EQ(pg.StringColumn("decision").From(votedCTE))))))))
		save := pg.WITH(votedCTE, scheduledCTE)(pg.SELECT(
			pg.StringColumn("reviewer_id").From(votedCTE),
			pg.StringColumn("decision").From(votedCTE),
			pg.StringColumn("reason").From(votedCTE),
			pg.TimestampzColumn("decided_at").From(votedCTE),
		).
			FROM(votedCTE).
			UNION_ALL(pg.SELECT(
				contentChangeReviewAssignments.ReviewerID,
				contentChangeReviewAssignments.Decision,
				contentChangeReviewAssignments.Reason,
				contentChangeReviewAssignments.DecidedAt,
			).
				FROM(contentChangeReviewAssignments).
				WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(input.ProposalID)).
					AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(input.RevisionID))).
					AND(contentChangeReviewAssignments.ReviewerID.EQ(uuidParam(input.ActorID))).
					AND(contentChangeReviewAssignments.RevokedAt.IS_NULL()).
					AND(contentChangeReviewAssignments.Decision.IS_NOT_NULL()).
					AND(pg.EXISTS(pg.SELECT(sqlOne).
						FROM(contentChangeProposalRevisions).
						WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
							AND(contentChangeProposalRevisions.ID.EQ(uuidParam(input.RevisionID))).
							AND(contentChangeProposalRevisions.ReviewVerifiedUntil.GT(statementTime))))))))
		err := jetQueryRow(ctx, tx, save).
			Scan(&decision.ReviewerID, &decision.Decision, &decision.Reason, &decision.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ReviewDecision{}, service.ErrReviewNotAllowed
		}
		if err != nil {
			return domain.ReviewDecision{}, err
		}
		if decision.Decision != input.Decision || decision.Reason != input.Reason {
			return domain.ReviewDecision{}, service.ErrReviewDecisionExists
		}

		return decision, nil
	})
}

func (s *ContentItemStore) GetReviewRevisionStatus(ctx context.Context, ref domain.ReviewRevisionRef) (domain.ReviewRevisionStatus, error) {
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	assignmentTable := contentChangeReviewAssignments.AS("a")
	decisionTable := contentChangeReviewDecisions.AS("d")
	votes := pg.SELECT(
		assignmentTable.ReviewerID.AS("reviewer_id"),
		assignmentTable.Slot.AS("slot"),
		assignmentTable.Decision.AS("decision"),
		assignmentTable.Reason.AS("reason"),
		assignmentTable.DecidedAt.AS("decided_at"),
	).
		FROM(assignmentTable).
		WHERE(assignmentTable.ProposalID.EQ(proposalTable.ID).
			AND(assignmentTable.RevisionID.EQ(proposalRevisionTable.ID)).
			AND(assignmentTable.RevokedAt.IS_NULL())).
		UNION_ALL(pg.SELECT(
			decisionTable.ReviewerID,
			pg.CAST(sqlZero).AS_SMALLINT(),
			decisionTable.Decision,
			decisionTable.Reason,
			decisionTable.CreatedAt,
		).
			FROM(decisionTable).
			WHERE(decisionTable.ProposalID.EQ(proposalTable.ID).
				AND(decisionTable.RevisionID.EQ(proposalRevisionTable.ID)))).AsTable("votes")
	reviewerID := pg.StringColumn("reviewer_id")
	slot := pg.IntegerColumn("slot")
	decision := pg.StringColumn("decision")
	reason := pg.StringColumn("reason")
	decidedAt := pg.TimestampzColumn("decided_at")
	voteTable := pg.LATERAL(pg.SELECT(
		reviewerID.From(votes).AS("reviewer_id"), slot.From(votes).AS("slot"),
		decision.From(votes).AS("decision"), reason.From(votes).AS("reason"),
		decidedAt.From(votes).AS("decided_at"),
	).FROM(votes)).AS("vote")

	query := pg.SELECT(
		proposalRevisionTable.ID,
		proposalTable.Status.EQ(openProposalState).
			AND(proposalRevisionTable.ID.EQ(proposalTable.HeadRevisionID)),
		proposalRevisionTable.ReviewTopicID,
		pg.COALESCE(proposalRevisionTable.ReviewVerifiedUntil.GT(statementTime), sqlFalse),
		pg.StringColumn("reviewer_id").From(voteTable),
		pg.IntegerColumn("slot").From(voteTable),
		pg.StringColumn("decision").From(voteTable),
		pg.StringColumn("reason").From(voteTable),
		pg.TimestampzColumn("decided_at").From(voteTable),
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID)).
			LEFT_JOIN(proposalRevisionTable, proposalRevisionTable.ProposalID.EQ(proposalTable.ID).
				AND(proposalRevisionTable.ID.EQ(pg.StringExp(pg.COALESCE(uuidParam(nullableString(ref.RevisionID)), proposalTable.HeadRevisionID))))).
			LEFT_JOIN(voteTable, sqlTrue)).
		WHERE(proposalTable.ID.EQ(uuidParam(ref.ProposalID)).
			AND(proposalReader(proposalTable, itemTable, ref.ActorID))).
		ORDER_BY(pg.IntegerColumn("slot").From(voteTable).ASC())
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return domain.ReviewRevisionStatus{}, err
	}
	defer rows.Close()
	var status domain.ReviewRevisionStatus
	for rows.Next() {
		var revisionID, topicID, reviewer, kind, reason *string
		var current *bool
		var verified bool
		var slot *int16
		var createdAt *time.Time
		if err = rows.Scan(&revisionID, &current, &topicID, &verified, &reviewer, &slot, &kind, &reason, &createdAt); err != nil {
			return domain.ReviewRevisionStatus{}, err
		}
		if revisionID == nil {
			return domain.ReviewRevisionStatus{}, service.ErrProposalRevisionNotFound
		}
		status.RevisionID, status.Current, status.TopicID = *revisionID, *current, stringFromPtr(topicID)
		status.EligibilityStale = status.Current && !verified
		if slot != nil && *slot != 0 {
			status.Assignments = append(status.Assignments, domain.ReviewAssignment{
				ReviewerID: *reviewer,
				Slot:       *slot,
				Decision:   domain.ReviewDecisionKind(stringFromPtr(kind)),
			})
		}
		if kind != nil {
			status.Decisions = append(status.Decisions, domain.ReviewDecision{
				ReviewerID: *reviewer,
				Decision:   domain.ReviewDecisionKind(*kind),
				Reason:     *reason,
				CreatedAt:  *createdAt,
				Legacy:     *slot == 0,
			})
		}
	}
	if err = rows.Err(); err != nil {
		return domain.ReviewRevisionStatus{}, err
	}
	if status.RevisionID == "" {
		return domain.ReviewRevisionStatus{}, service.ErrProposalNotFound
	}

	return status, nil
}
