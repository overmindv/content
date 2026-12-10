package postgres

import (
	"context"
	"errors"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
)

type proposalMerge struct {
	itemID   string
	status   domain.ChangeProposalStatus
	headID   string
	baseID   string
	authorID string
	initial  bool
	mergedID *string
}

type mergeSource struct {
	text         string
	message      string
	attachments  attachmentRevision
	review       domain.ReviewRevisionStatus
	changedBytes *int
}

func (s *ContentItemStore) MergeChangeProposal(ctx context.Context, input domain.MergeChangeProposalInput) (domain.MergeChangeProposalResult, error) {
	var result domain.MergeChangeProposalResult
	var pending bool
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		proposal, material, err := lockProposalMerge(ctx, tx, input)
		if err != nil {
			return err
		}
		if proposal.headID != input.ExpectedHeadID {
			return service.ErrRevisionConflict
		}
		result.ContentItemID = proposal.itemID
		if proposal.status == domain.ChangeProposalMerged && proposal.mergedID != nil {
			result.PublishedRevisionID = *proposal.mergedID

			return nil
		}
		if proposal.status != domain.ChangeProposalOpen || material.hidden {
			return service.ErrInvalidState
		}
		if err = checkMergeBase(proposal, material); err != nil {
			return err
		}
		source, err := loadMergeSource(ctx, tx, input.ProposalID, proposal)
		if err != nil {
			return err
		}
		revisionID := proposal.baseID
		if proposal.initial {
			if err = s.requireInitialDraftBindings(ctx, tx, proposal.itemID, revisionID); err != nil {
				return err
			}
		} else {
			var ready bool
			revisionID, ready, err = s.prepareMergeRevision(ctx, tx, input, proposal, source.attachments)
			if err != nil {
				return err
			}
			if !ready {
				pending = true

				return nil
			}
			if err = createMergedRevision(ctx, tx, input, proposal, source, revisionID); err != nil {
				return err
			}
		}
		if err = s.publishMergedRevision(ctx, tx, input, proposal, source, revisionID); err != nil {
			return err
		}
		result.PublishedRevisionID = revisionID

		return nil
	})
	if err != nil {
		return domain.MergeChangeProposalResult{}, err
	}
	if pending {
		return domain.MergeChangeProposalResult{}, service.ErrAttachmentsPending
	}

	return result, nil
}

func checkMergeBase(p proposalMerge, item lockedContentItem) error {
	if p.initial {
		if item.status != domain.ContentStatusDraft || item.publishedRevisionID != "" {
			return service.ErrInvalidState
		}
		if p.baseID != item.revisionID {
			return service.ErrMergeConflict
		}

		return nil
	}
	if item.status != domain.ContentStatusPublished {
		return service.ErrInvalidState
	}
	if p.baseID != item.publishedRevisionID {
		return service.ErrMergeConflict
	}

	return nil
}

func lockProposalMerge(ctx context.Context, tx pgx.Tx, input domain.MergeChangeProposalInput) (proposalMerge, lockedContentItem, error) {
	var p proposalMerge
	stmt := pg.SELECT(contentChangeProposals.ContentItemID).
		FROM(contentChangeProposals).
		WHERE(contentChangeProposals.ID.EQ(uuidParam(input.ProposalID)))
	err := jetQueryRow(ctx, tx, stmt).Scan(&p.itemID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, lockedContentItem{}, service.ErrProposalNotFound
	}
	if err != nil {
		return p, lockedContentItem{}, err
	}
	// Порядок блокировок совпадает с редактированием и удалением материала.
	material, err := lockOwnedContentItem(ctx, tx, p.itemID, input.ActorID)
	if errors.Is(err, service.ErrNotFound) {
		return p, lockedContentItem{}, service.ErrProposalNotFound
	}
	if err != nil {
		return p, lockedContentItem{}, err
	}
	proposalTable := contentChangeProposals.AS("p")
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	query := pg.SELECT(
		proposalTable.Status,
		proposalTable.HeadRevisionID,
		pg.COALESCE(proposalRevisionTable.BaseRevisionID, proposalTable.BaseRevisionID),
		proposalTable.AuthorID,
		proposalTable.MergedRevisionID,
		proposalTable.InitialPublication,
	).
		FROM(proposalTable.
			INNER_JOIN(proposalRevisionTable, proposalRevisionTable.ProposalID.EQ(proposalTable.ID).
				AND(proposalRevisionTable.ID.EQ(proposalTable.HeadRevisionID)))).
		WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
			AND(proposalTable.ContentItemID.EQ(uuidParam(p.itemID)))).FOR(pg.UPDATE().OF(proposalTable))
	err = jetQueryRow(ctx, tx, query).Scan(&p.status, &p.headID, &p.baseID, &p.authorID, &p.mergedID, &p.initial)
	if errors.Is(err, pgx.ErrNoRows) {
		err = service.ErrProposalNotFound
	}

	return p, material, err
}

func loadMergeSource(ctx context.Context, tx pgx.Tx, proposalID string, proposal proposalMerge) (mergeSource, error) {
	var result mergeSource
	var text, topicID, baseText *string
	var snapshot, verified, unresolved bool
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	topicTable := contentItemTopics.AS("t")
	reviewThreads := contentChangeReviewThreads.AS("t")
	maxSourceBytes := pg.CAST(valueParam(validator.MaxSourceBytes)).AS_INTEGER()
	proposedSource := pg.CASE().
		WHEN(pg.OCTET_LENGTH(proposalRevisionTable.Source).LT_EQ(maxSourceBytes)).
		THEN(proposalRevisionTable.Source)
	baseSource := pg.CASE().
		WHEN(pg.OCTET_LENGTH(contentRevisions.Source).LT_EQ(maxSourceBytes)).
		THEN(contentRevisions.Source)
	baseRevision := pg.SELECT(baseSource).
		FROM(contentRevisions).
		WHERE(contentRevisions.ID.EQ(uuidParam(proposal.baseID)))
	query := pg.SELECT(
		proposedSource,
		proposalRevisionTable.Message,
		scalar(baseRevision),
		proposalRevisionTable.AttachmentsSnapshot,
		scalar(pg.SELECT(topicTable.TopicID).
			FROM(topicTable).
			WHERE(topicTable.ContentItemID.EQ(uuidParam(proposal.itemID)).
				AND(topicTable.TopicID.EQ(proposalRevisionTable.ReviewTopicID)))),
		pg.COALESCE(proposalRevisionTable.ReviewVerifiedUntil.GT(statementTime), sqlFalse),
		pg.EXISTS(pg.SELECT(sqlOne).
			FROM(reviewThreads).
			WHERE(reviewThreads.ProposalID.EQ(uuidParam(proposalID)).
				AND(reviewThreads.RevisionID.EQ(uuidParam(proposal.headID))).
				AND(reviewThreads.ResolvedAt.IS_NULL()))),
	).
		FROM(proposalRevisionTable).
		WHERE(proposalRevisionTable.ProposalID.EQ(uuidParam(proposalID)).
			AND(proposalRevisionTable.ID.EQ(uuidParam(proposal.headID))))
	if err := jetQueryRow(ctx, tx, query).
		Scan(&text, &result.message, &baseText, &snapshot, &topicID, &verified, &unresolved); err != nil {
		return result, err
	}
	if topicID == nil || !verified {
		return result, service.ErrReviewRequired
	}
	assignments, err := loadActiveAssignments(ctx, tx, proposalID, proposal.headID)
	if err != nil {
		return result, err
	}
	result.review = domain.ReviewRevisionStatus{
		TopicID:     *topicID,
		Assignments: assignments,
	}
	if outcome, _ := result.review.Outcome(); outcome != domain.ReviewApproved {
		return result, service.ErrReviewRequired
	}
	if unresolved {
		return result, service.ErrUnresolvedReviewThreads
	}
	if text == nil {
		return result, validator.ValidateSourceSize(validator.MaxSourceBytes + 1)
	}
	photos, err := validator.PublishablePhotoIDs(domain.ContentFormatMarkdown, *text)
	if err != nil {
		return result, err
	}
	result.text = *text
	if !proposal.initial && baseText != nil {
		changed := changedEditorialBytes(*baseText, *text)
		result.changedBytes = &changed
	}
	result.attachments = attachmentRevision{
		revisionID: proposal.baseID,
	}
	if snapshot {
		result.attachments = attachmentRevision{
			proposalID: proposalID,
			revisionID: proposal.headID,
		}
	}
	if err = requireRevisionPhotos(ctx, tx, proposal.itemID, result.attachments, photos); err != nil {
		return result, err
	}

	return result, nil
}

func createMergedRevision(ctx context.Context, tx pgx.Tx, input domain.MergeChangeProposalInput,
	p proposalMerge, source mergeSource, revisionID string) error {
	insertRevision := contentRevisions.INSERT(
		contentRevisions.ID,
		contentRevisions.ContentItemID,
		contentRevisions.Revision,
		contentRevisions.Format,
		contentRevisions.Source,
		contentRevisions.SourceHash,
		contentRevisions.Message,
		contentRevisions.CreatedBy,
	).
		VALUES(
			uuidParam(revisionID),
			uuidParam(p.itemID),
			scalar(pg.SELECT(pg.IntExp(pg.COALESCE(pg.MAXi(contentRevisions.Revision), sqlZero)).ADD(sqlOne)).
				FROM(contentRevisions).
				WHERE(contentRevisions.ContentItemID.EQ(uuidParam(p.itemID)))),
			pg.NewEnumValue("markdown"),
			pg.Text(source.text),
			pg.CAST(valueParam(hashSource(source.text))).AS_TEXT(),
			pg.Text(source.message),
			uuidParam(p.authorID),
		)
	if _, err := jetExec(ctx, tx, insertRevision); err != nil {
		return err
	}
	copyAssets := contentAssets.INSERT(
		contentAssets.ID,
		contentAssets.ContentItemID,
		contentAssets.RevisionID,
		contentAssets.AssetID,
		contentAssets.Kind,
		contentAssets.Title,
		contentAssets.Position,
	).
		QUERY(pg.SELECT(
			randomUUID,
			uuidParam(p.itemID),
			uuidParam(revisionID),
			contentAssets.AssetID,
			contentAssets.Kind,
			contentAssets.Title,
			contentAssets.Position,
		).
			FROM(contentAssets).
			WHERE(assetsAtRevision(p.itemID, source.attachments)).
			ORDER_BY(contentAssets.Position.ASC(), contentAssets.ID.ASC()).FETCH_FIRST(pg.Int(int64(validator.MaxAssets))).ROWS_ONLY())
	if _, err := jetExec(ctx, tx, copyAssets); err != nil {
		return err
	}

	return promoteMergeBinding(ctx, tx, input.ProposalID, revisionID)
}

func (s *ContentItemStore) publishMergedRevision(ctx context.Context, tx pgx.Tx, input domain.MergeChangeProposalInput,
	p proposalMerge, source mergeSource, revisionID string) error {
	if err := s.retireAttachmentBindings(ctx, tx, input.ProposalID, true); err != nil {
		return err
	}
	markMerged := contentChangeProposals.UPDATE(contentChangeProposals.Status, contentChangeProposals.MergedRevisionID, contentChangeProposals.ClosedAt).
		SET(mergedProposalState, uuidParam(revisionID), statementTime).
		WHERE(contentChangeProposals.ID.EQ(uuidParam(input.ProposalID)).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(contentChangeProposalRevisions).
				WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
					AND(contentChangeProposalRevisions.ID.EQ(uuidParam(p.headID))).
					AND(contentChangeProposalRevisions.ReviewVerifiedUntil.GT(statementTime))))))
	tag, err := jetExec(ctx, tx, markMerged)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return service.ErrReviewRequired
	}
	if err = cancelReviewCheck(ctx, tx, input.ProposalID, p.headID); err != nil {
		return err
	}
	publish := contentItems.UPDATE(
		contentItems.Status,
		contentItems.PublishedRevisionID,
		contentItems.CurrentRevisionID,
		contentItems.PublishedAt,
		contentItems.UpdatedAt,
		contentItems.UpdatedBy,
	).
		SET(
			publishedState,
			uuidParam(revisionID),
			pg.CASE().WHEN(contentItems.CurrentRevisionID.EQ(contentItems.PublishedRevisionID)).THEN(uuidParam(revisionID)).ELSE(contentItems.CurrentRevisionID),
			statementTime,
			statementTime,
			uuidParam(input.ActorID),
		).
		WHERE(contentItems.ID.EQ(uuidParam(p.itemID)))
	if _, err := jetExec(ctx, tx, publish); err != nil {
		return err
	}

	return s.recordMergePublication(ctx, tx, input.ProposalID, p, source.review, source.changedBytes)
}

func (s *ContentItemStore) recordMergePublication(ctx context.Context, tx pgx.Tx, proposalID string, p proposalMerge, review domain.ReviewRevisionStatus, changedBytes *int) error {
	item, err := s.get(ctx, tx, p.itemID, "")
	if err != nil {
		return err
	}
	if err = s.enqueueContentItem(ctx, tx, eventContentItemUpdated, item); err != nil {
		return err
	}
	version, err := s.recordMaterialState(ctx, tx, item, false)
	if err != nil {
		return err
	}

	return s.enqueueEditorialActivity(ctx, tx, item, version, proposalID, p, review, changedBytes)
}
