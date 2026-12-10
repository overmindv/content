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

func (s *ContentItemStore) SubmitInitialPublication(ctx context.Context, input domain.SubmitInitialPublicationInput) (domain.ChangeProposal, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	item, err := lockOwnedContentItem(ctx, tx, input.ContentItemID, input.AuthorID)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if item.hidden {
		return domain.ChangeProposal{}, service.ErrInvalidState
	}
	if item.publishedRevisionID != "" {
		return replayInitialPublication(ctx, tx, input)
	}
	if item.status != domain.ContentStatusDraft {
		return domain.ChangeProposal{}, service.ErrInvalidState
	}
	if err = item.checkRevision(input.ExpectedRevisionID); err != nil {
		return domain.ChangeProposal{}, err
	}
	var openID, baseID string
	var initial bool
	stmt := pg.SELECT(contentChangeProposals.ID, contentChangeProposals.BaseRevisionID, contentChangeProposals.InitialPublication).
		FROM(contentChangeProposals).
		WHERE(contentChangeProposals.ContentItemID.EQ(uuidParam(input.ContentItemID)).
			AND(contentChangeProposals.AuthorID.EQ(uuidParam(input.AuthorID))).
			AND(contentChangeProposals.Status.EQ(openProposalState))).FOR(pg.UPDATE())
	err = jetQueryRow(ctx, tx, stmt).Scan(&openID, &baseID, &initial)
	switch {
	case err == nil && !initial:
		return domain.ChangeProposal{}, service.ErrProposalExists
	case err == nil && baseID == item.revisionID:
		return finishProposalWrite(ctx, tx, openID, input.AuthorID)
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return domain.ChangeProposal{}, err
	}
	if err = validatePublication(ctx, tx, input.ContentItemID, item.revisionID); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = s.requireInitialDraftBindings(ctx, tx, input.ContentItemID, item.revisionID); err != nil {
		return domain.ChangeProposal{}, err
	}
	var source string
	var hasTopic bool
	draftForReview := pg.SELECT(contentRevisions.Source, pg.EXISTS(pg.SELECT(sqlOne).
		FROM(contentItemTopics).
		WHERE(contentItemTopics.ContentItemID.EQ(uuidParam(input.ContentItemID))))).
		FROM(contentRevisions).
		WHERE(contentRevisions.ContentItemID.EQ(uuidParam(input.ContentItemID)).
			AND(contentRevisions.ID.EQ(uuidParam(item.revisionID))))
	if err = jetQueryRow(ctx, tx, draftForReview).Scan(&source, &hasTopic); err != nil {
		return domain.ChangeProposal{}, err
	}
	if !hasTopic {
		return domain.ChangeProposal{}, validator.Error{
			Message: "a topic is required for initial publication review",
		}
	}
	if openID != "" {
		if err = s.invalidateInitialPublication(ctx, tx, input.ContentItemID, input.AuthorID); err != nil {
			return domain.ChangeProposal{}, err
		}
	}

	proposalID, headID := uuid.NewString(), uuid.NewString()
	insertInitial := contentChangeProposals.INSERT(
		contentChangeProposals.ID,
		contentChangeProposals.ContentItemID,
		contentChangeProposals.BaseRevisionID,
		contentChangeProposals.HeadRevisionID,
		contentChangeProposals.AuthorID,
		contentChangeProposals.InitialPublication,
	).
		VALUES(
			uuidParam(proposalID),
			uuidParam(input.ContentItemID),
			uuidParam(item.revisionID),
			uuidParam(headID),
			uuidParam(input.AuthorID),
			sqlTrue,
		)
	if _, err = jetExec(ctx, tx, insertInitial); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = s.insertProposalRevision(ctx, tx, proposalID, headID, "", nil, 1, source, ""); err != nil {
		return domain.ChangeProposal{}, err
	}
	target := attachmentRevision{
		revisionID: headID,
		proposalID: proposalID,
	}
	if err = s.saveRevisionAttachments(ctx, tx, input.ContentItemID, input.AuthorID,
		target, attachmentRevision{
			revisionID: item.revisionID,
		}, nil); err != nil {
		return domain.ChangeProposal{}, err
	}

	return finishProposalWrite(ctx, tx, proposalID, input.AuthorID)
}

func replayInitialPublication(ctx context.Context, tx pgx.Tx, input domain.SubmitInitialPublicationInput) (domain.ChangeProposal, error) {
	var id string
	stmt := pg.SELECT(contentChangeProposals.ID).
		FROM(contentChangeProposals).
		WHERE(contentChangeProposals.ContentItemID.EQ(uuidParam(input.ContentItemID)).
			AND(contentChangeProposals.BaseRevisionID.EQ(uuidParam(input.ExpectedRevisionID))).
			AND(contentChangeProposals.AuthorID.EQ(uuidParam(input.AuthorID))).
			AND(contentChangeProposals.InitialPublication).
			AND(contentChangeProposals.Status.EQ(mergedProposalState)))
	err := jetQueryRow(ctx, tx, stmt).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, service.ErrInvalidState
	}
	if err != nil {
		return domain.ChangeProposal{}, err
	}

	return finishProposalWrite(ctx, tx, id, input.AuthorID)
}

func (s *ContentItemStore) requireInitialDraftBindings(ctx context.Context, tx pgx.Tx, itemID, revisionID string) error {
	if s.manageAttachments {
		return s.requireAttachmentBindings(ctx, tx, itemID, revisionID)
	}
	var attached bool
	stmt := pg.SELECT(pg.EXISTS(pg.SELECT(sqlOne).
		FROM(contentAssets).
		WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
			AND(contentAssets.RevisionID.EQ(uuidParam(revisionID))))))
	if err := jetQueryRow(ctx, tx, stmt).Scan(&attached); err != nil {
		return err
	}
	if attached {
		return service.ErrMediaUnavailable
	}

	return nil
}

func (s *ContentItemStore) invalidateInitialPublication(ctx context.Context, tx pgx.Tx, itemID, actorID string) error {
	closeOpen := contentChangeProposals.UPDATE(contentChangeProposals.Status, contentChangeProposals.ClosedAt).
		SET(closedProposalState, statementTime).
		WHERE(contentChangeProposals.ContentItemID.EQ(uuidParam(itemID)).
			AND(contentChangeProposals.AuthorID.EQ(uuidParam(actorID))).
			AND(contentChangeProposals.Status.EQ(openProposalState)).
			AND(contentChangeProposals.InitialPublication)).
		RETURNING(contentChangeProposals.ID, contentChangeProposals.HeadRevisionID)

	return s.retireInvalidatedProposal(ctx, tx, jetQueryRow(ctx, tx, closeOpen))
}

func (s *ContentItemStore) retireInvalidatedProposal(ctx context.Context, tx pgx.Tx, row scanner) error {
	var id, headID string
	err := row.Scan(&id, &headID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	return s.retireClosedProposal(ctx, tx, id, headID)
}
