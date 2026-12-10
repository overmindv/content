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

func pinReviewTopic(ctx context.Context, tx pgx.Tx, proposalID string, scope reviewScope, topicID string) error {
	var pinned bool
	pinnedCTE := pg.CTE("pinned").AS(contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewTopicID).
		SET(uuidParam(topicID)).
		WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeProposalRevisions.ID.EQ(uuidParam(scope.headID))).
			AND(contentChangeProposalRevisions.ReviewTopicID.IS_NULL()).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(contentItemTopics).
				WHERE(contentItemTopics.ContentItemID.EQ(uuidParam(scope.itemID)).
					AND(contentItemTopics.TopicID.EQ(uuidParam(topicID))))))).
		RETURNING(sqlOne))
	setTopic := pg.WITH(pinnedCTE)(pg.SELECT(pg.EXISTS(pg.SELECT(sqlOne).
		FROM(contentItemTopics).
		WHERE(contentItemTopics.ContentItemID.EQ(uuidParam(scope.itemID)).
			AND(contentItemTopics.TopicID.EQ(uuidParam(topicID))))).
		AND(pg.EXISTS(pg.SELECT(sqlOne).
			FROM(pinnedCTE)).
			OR(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(contentChangeProposalRevisions).
				WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(proposalID)).
					AND(contentChangeProposalRevisions.ID.EQ(uuidParam(scope.headID))).
					AND(contentChangeProposalRevisions.ReviewTopicID.EQ(uuidParam(topicID)))))))))
	if err := jetQueryRow(ctx, tx, setTopic).Scan(&pinned); err != nil {
		return err
	}
	if !pinned {
		return validator.Error{
			Message: "topic does not match the review revision",
		}
	}

	return nil
}

func fillReviewSlots(ctx context.Context, tx pgx.Tx, proposalID string, scope reviewScope, candidates []string) error {
	active, err := loadActiveAssignments(ctx, tx, proposalID, scope.headID)
	if err != nil {
		return err
	}
	status := domain.ReviewRevisionStatus{
		Assignments: active,
	}
	state, wait := status.Outcome()
	if state != domain.ReviewWaitingCandidates || len(candidates) == 0 {
		return nil
	}
	used, err := loadUsedCandidates(ctx, tx, proposalID, scope.headID, candidates)
	if err != nil {
		return err
	}
	for _, assignment := range pickReviewAssignments(scope, wait, active, candidates, used) {
		insert := contentChangeReviewAssignments.INSERT(
			contentChangeReviewAssignments.ProposalID,
			contentChangeReviewAssignments.RevisionID,
			contentChangeReviewAssignments.ReviewerID,
			contentChangeReviewAssignments.Slot,
		).
			VALUES(
				uuidParam(proposalID),
				uuidParam(scope.headID),
				uuidParam(assignment.ReviewerID),
				pg.CAST(valueParam(assignment.Slot)).AS_SMALLINT(),
			)
		if _, err = jetExec(ctx, tx, insert); err != nil {
			return err
		}
	}

	return nil
}

// AssignReviewers принимает кандидатов в порядке рейтинга из доверенного источника.
func (s *ContentItemStore) AssignReviewers(ctx context.Context, input domain.ReviewAssignmentRequest) error {
	candidates, err := normalizeReviewCandidates(input.RankedCandidateIDs)
	if err != nil {
		return err
	}
	topic, err := uuid.Parse(input.TopicID)
	if err != nil || topic == uuid.Nil {
		return validator.Error{
			Message: "invalid review topic",
		}
	}

	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		scope, err := lockReviewTarget(ctx, tx, input.ProposalID, input.RevisionID)
		if err != nil {
			return err
		}
		if err = pinReviewTopic(ctx, tx, input.ProposalID, scope, topic.String()); err != nil {
			return err
		}
		if err = fillReviewSlots(ctx, tx, input.ProposalID, scope, candidates); err != nil {
			return err
		}
		stmt := contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewCheckToken, contentChangeProposalRevisions.ReviewVerifiedUntil).
			SET(pg.NULL, statementTimeAfter(reviewVerificationSeconds)).
			WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
				AND(contentChangeProposalRevisions.ID.EQ(uuidParam(scope.headID))))
		_, err = jetExec(ctx, tx, stmt)

		return err
	})
}

func normalizeReviewCandidates(raw []string) ([]string, error) {
	if len(raw) > domain.MaxReviewCandidates {
		return nil, validator.Error{
			Message: "too many review candidates",
		}
	}
	result := make([]string, 0, len(raw))
	for _, value := range raw {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil {
			return nil, validator.Error{
				Message: "invalid review candidate",
			}
		}
		result = append(result, id.String())
	}

	return result, nil
}

func (s *ContentItemStore) RevokeReviewAssignment(ctx context.Context, proposalID, revisionID, reviewerID string) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := lockReviewTarget(ctx, tx, proposalID, revisionID); err != nil {
			return err
		}
		if err := revokeAssignments(ctx, tx, proposalID, revisionID, []string{reviewerID}); err != nil {
			return err
		}
		stmt := contentChangeProposalRevisions.UPDATE(contentChangeProposalRevisions.ReviewCheckToken, contentChangeProposalRevisions.ReviewDueAt).
			SET(pg.NULL, statementTime).
			WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(proposalID)).
				AND(contentChangeProposalRevisions.ID.EQ(uuidParam(revisionID))).
				AND(contentChangeProposalRevisions.ReviewDueAt.IS_NOT_NULL()))
		_, err := jetExec(ctx, tx, stmt)

		return err
	})
}

func revokeAssignments(ctx context.Context, tx pgx.Tx, proposalID, revisionID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	revokedCTE := pg.CTE("revoked", pg.IntegerColumn("slot")).AS(contentChangeReviewAssignments.UPDATE(contentChangeReviewAssignments.RevokedAt).
		SET(pg.NOW()).
		WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(revisionID))).
			AND(contentChangeReviewAssignments.ReviewerID.EQ(pg.ANY(uuidArray(ids)))).
			AND(contentChangeReviewAssignments.RevokedAt.IS_NULL())).
		RETURNING(contentChangeReviewAssignments.Slot))
	revoke := pg.WITH(revokedCTE)(contentChangeReviewAssignments.UPDATE(contentChangeReviewAssignments.RevokedAt).
		SET(pg.NOW()).
		WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(revisionID))).
			AND(contentChangeReviewAssignments.Slot.EQ(pg.RawInt("3"))).
			AND(contentChangeReviewAssignments.RevokedAt.IS_NULL()).
			AND(contentChangeReviewAssignments.ReviewerID.NOT_EQ(pg.ALL(uuidArray(ids)))).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(revokedCTE).
				WHERE(pg.IntegerColumn("slot").From(revokedCTE).IN(sqlOne, sqlTwo))))))
	_, err := jetExec(ctx, tx, revoke)

	return err
}

func lockReviewTarget(ctx context.Context, q queryer, proposalID, revisionID string) (reviewScope, error) {
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	stmt := pg.SELECT(
		proposalTable.Status,
		proposalTable.HeadRevisionID,
		proposalTable.AuthorID,
		itemTable.CreatedBy,
		proposalTable.ContentItemID,
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID))).
		WHERE(proposalTable.ID.EQ(uuidParam(proposalID)).
			AND(activeReviewTarget(proposalTable, itemTable))).FOR(pg.UPDATE().OF(proposalTable))
	scope, err := scanReviewScope(jetQueryRow(ctx, q, stmt))
	if err != nil {
		return reviewScope{}, err
	}
	if scope.status != domain.ChangeProposalOpen {
		return reviewScope{}, service.ErrInvalidState
	}
	if scope.headID != revisionID {
		return reviewScope{}, service.ErrRevisionConflict
	}

	return scope, nil
}

func loadActiveAssignments(ctx context.Context, q queryer, proposalID, revisionID string) ([]domain.ReviewAssignment, error) {
	query := pg.SELECT(
		contentChangeReviewAssignments.ReviewerID,
		contentChangeReviewAssignments.Slot,
		pg.COALESCE(contentChangeReviewAssignments.Decision, pg.NewEnumValue("")),
	).
		FROM(contentChangeReviewAssignments).
		WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(revisionID))).
			AND(contentChangeReviewAssignments.RevokedAt.IS_NULL()))
	rows, err := jetQuery(ctx, q, query)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.ReviewAssignment, error) {
		var assignment domain.ReviewAssignment
		err := row.Scan(&assignment.ReviewerID, &assignment.Slot, &assignment.Decision)

		return assignment, err
	})
}

func loadUsedCandidates(ctx context.Context, q queryer, proposalID, revisionID string, candidates []string) (map[string]struct{}, error) {
	query := pg.SELECT(contentChangeReviewAssignments.ReviewerID).
		FROM(contentChangeReviewAssignments).
		WHERE(contentChangeReviewAssignments.ProposalID.EQ(uuidParam(proposalID)).
			AND(contentChangeReviewAssignments.RevisionID.EQ(uuidParam(revisionID))).
			AND(contentChangeReviewAssignments.ReviewerID.EQ(pg.ANY(uuidArray(candidates)))))
	rows, err := jetQuery(ctx, q, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := make(map[string]struct{}, len(candidates))
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		used[id] = struct{}{}
	}

	return used, rows.Err()
}

func pickReviewAssignments(scope reviewScope, wait domain.ReviewWaitReason, active []domain.ReviewAssignment, candidates []string, used map[string]struct{}) []domain.ReviewAssignment {
	var occupied [4]bool
	for _, a := range active {
		occupied[a.Slot] = true
	}
	first, last := int16(1), int16(2)
	if wait == domain.ReviewNeedsTiebreaker {
		first, last = 3, 3
	}
	assignments := make([]domain.ReviewAssignment, 0, 2)
	for slot := first; slot <= last; slot++ {
		if occupied[slot] {
			continue
		}
		var selected string
		for _, candidate := range candidates {
			_, seen := used[candidate]
			if seen || candidate == scope.author {
				continue
			}
			if selected == "" {
				selected = candidate
			}
			if slot < 3 && candidate == scope.owner {
				selected = candidate

				break
			}
			if slot == 3 {
				break
			}
		}
		if selected != "" {
			assignments = append(assignments, domain.ReviewAssignment{
				ReviewerID: selected,
				Slot:       slot,
			})
			used[selected] = struct{}{}
		}
	}

	return assignments
}

func requireActiveReviewer(ctx context.Context, q queryer, actor domain.ReviewActor, headID string) error {
	var found int
	assignmentTable := contentChangeReviewAssignments.AS("a")
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	query := pg.SELECT(sqlOne).
		FROM(assignmentTable.
			INNER_JOIN(proposalRevisionTable, proposalRevisionTable.ProposalID.EQ(assignmentTable.ProposalID).
				AND(proposalRevisionTable.ID.EQ(assignmentTable.RevisionID)))).
		WHERE(assignmentTable.ProposalID.EQ(uuidParam(actor.ProposalID)).
			AND(assignmentTable.RevisionID.EQ(uuidParam(headID))).
			AND(assignmentTable.ReviewerID.EQ(uuidParam(actor.ActorID))).
			AND(assignmentTable.RevokedAt.IS_NULL()).
			AND(proposalRevisionTable.ReviewVerifiedUntil.GT(statementTime)))
	err := jetQueryRow(ctx, q, query).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return service.ErrProposalNotFound
	}

	return err
}
