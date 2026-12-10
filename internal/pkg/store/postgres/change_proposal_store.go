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

func (s *ContentItemStore) OpenChangeProposal(ctx context.Context, input domain.OpenChangeProposalInput) (domain.ChangeProposal, error) {
	photos, err := draftPhotoIDs(domain.ContentFormatMarkdown, input.Source)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var publishedRevisionID string
	var sameText bool
	itemTable := contentItems.AS("i")
	revisionTable := contentRevisions.AS("r")
	getPublishedRevision := pg.SELECT(itemTable.PublishedRevisionID, revisionTable.Source.EQ(pg.Text(input.Source))).
		FROM(itemTable.
			INNER_JOIN(revisionTable, revisionTable.ContentItemID.EQ(itemTable.ID).
				AND(revisionTable.ID.EQ(itemTable.PublishedRevisionID)))).
		WHERE(itemTable.ID.EQ(uuidParam(input.ContentItemID)).
			AND(itemTable.Status.EQ(publishedState)).
			AND(pg.NOT(itemTable.ModerationHidden))).FOR(pg.SHARE().OF(itemTable))
	err = jetQueryRow(ctx, tx, getPublishedRevision).Scan(&publishedRevisionID, &sameText)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, service.ErrNotFound
	}
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if publishedRevisionID != input.BaseRevisionID {
		return domain.ChangeProposal{}, service.ErrRevisionConflict
	}
	if sameText && input.Attachments == nil {
		return domain.ChangeProposal{}, service.ErrProposalNoChange
	}

	proposalID, headID := uuid.NewString(), uuid.NewString()
	insertProposal := contentChangeProposals.INSERT(
		contentChangeProposals.ID,
		contentChangeProposals.ContentItemID,
		contentChangeProposals.BaseRevisionID,
		contentChangeProposals.HeadRevisionID,
		contentChangeProposals.AuthorID,
	).
		VALUES(
			uuidParam(proposalID),
			uuidParam(input.ContentItemID),
			uuidParam(publishedRevisionID),
			uuidParam(headID),
			uuidParam(input.AuthorID),
		).
		ON_CONFLICT(contentChangeProposals.ContentItemID, contentChangeProposals.AuthorID).WHERE(contentChangeProposals.Status.EQ(openProposalState)).DO_NOTHING()
	tag, err := jetExec(ctx, tx, insertProposal)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if tag.RowsAffected() == 0 {
		return domain.ChangeProposal{}, service.ErrProposalExists
	}
	if err = s.insertProposalRevision(ctx, tx, proposalID, headID, "", nil, 1, input.Source, input.Message); err != nil {
		return domain.ChangeProposal{}, err
	}
	target := attachmentRevision{
		revisionID: headID,
		proposalID: proposalID,
	}
	if err = s.saveRevisionAttachments(ctx, tx, input.ContentItemID, input.AuthorID,
		target, attachmentRevision{
			revisionID: publishedRevisionID,
		}, input.Attachments); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = requireRevisionPhotos(ctx, tx, input.ContentItemID, target, photos); err != nil {
		return domain.ChangeProposal{}, err
	}

	return finishProposalWrite(ctx, tx, proposalID, input.AuthorID)
}

func (s *ContentItemStore) GetChangeProposal(ctx context.Context, id, actorID string) (domain.ChangeProposal, error) {
	return getProposal(ctx, s.db, id, actorID, false)
}

func (s *ContentItemStore) AppendChangeProposalRevision(ctx context.Context, input domain.AppendChangeProposalRevisionInput) (domain.ChangeProposal, error) {
	return s.appendProposalRevision(ctx, input, "")
}

func (s *ContentItemStore) RebaseChangeProposal(ctx context.Context, input domain.RebaseChangeProposalInput) (domain.ChangeProposal, error) {
	if input.BaseRevisionID == "" {
		return domain.ChangeProposal{}, service.ErrMergeConflict
	}

	return s.appendProposalRevision(ctx, input.AppendChangeProposalRevisionInput, input.BaseRevisionID)
}

func (s *ContentItemStore) appendProposalRevision(ctx context.Context, input domain.AppendChangeProposalRevisionInput, newBaseID string) (domain.ChangeProposal, error) {
	photos, err := draftPhotoIDs(domain.ContentFormatMarkdown, input.Source)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	itemID, err := lockProposalEditMaterial(ctx, tx, input, newBaseID)
	if err != nil {
		return domain.ChangeProposal{}, err
	}

	var state domain.ChangeProposalStatus
	var headID, baseID string
	var initial bool
	lockProposal := pg.SELECT(
		contentChangeProposals.Status,
		contentChangeProposals.HeadRevisionID,
		contentChangeProposals.BaseRevisionID,
		contentChangeProposals.InitialPublication,
	).
		FROM(contentChangeProposals).
		WHERE(contentChangeProposals.ID.EQ(uuidParam(input.ProposalID)).
			AND(contentChangeProposals.AuthorID.EQ(uuidParam(input.AuthorID)))).FOR(pg.UPDATE())
	err = jetQueryRow(ctx, tx, lockProposal).Scan(&state, &headID, &baseID, &initial)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, service.ErrProposalNotFound
	}
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if state != domain.ChangeProposalOpen || initial {
		return domain.ChangeProposal{}, service.ErrInvalidState
	}
	if headID != input.ExpectedHeadID {
		return domain.ChangeProposal{}, service.ErrRevisionConflict
	}

	nextID := uuid.NewString()
	var ordinal int32
	var hasSnapshot, sameText bool
	var baseOverride *string
	getHead := pg.SELECT(
		contentChangeProposalRevisions.Ordinal,
		contentChangeProposalRevisions.AttachmentsSnapshot,
		contentChangeProposalRevisions.Source.EQ(pg.Text(input.Source)),
		contentChangeProposalRevisions.BaseRevisionID,
	).
		FROM(contentChangeProposalRevisions).
		WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
			AND(contentChangeProposalRevisions.ID.EQ(uuidParam(headID))))
	err = jetQueryRow(ctx, tx, getHead).Scan(&ordinal, &hasSnapshot, &sameText, &baseOverride)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, service.ErrInvalidState
	}
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if baseOverride != nil {
		baseID = *baseOverride
	}
	if newBaseID != "" {
		if newBaseID == baseID {
			return domain.ChangeProposal{}, service.ErrInvalidState
		}
		baseID, baseOverride = newBaseID, &newBaseID
	} else if sameText && input.Attachments == nil {
		return domain.ChangeProposal{}, service.ErrProposalNoChange
	}
	if err = retireMergeCandidate(ctx, tx, input.ProposalID); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = s.insertProposalRevision(ctx, tx, input.ProposalID, nextID, headID, baseOverride, ordinal+1, input.Source, input.Message); err != nil {
		return domain.ChangeProposal{}, err
	}
	source := attachmentRevision{
		revisionID: baseID,
	}
	if hasSnapshot {
		source = attachmentRevision{
			revisionID: headID,
			proposalID: input.ProposalID,
		}
	}
	target := attachmentRevision{
		revisionID: nextID,
		proposalID: input.ProposalID,
	}
	if err = s.saveRevisionAttachments(ctx, tx, itemID, input.AuthorID, target, source, input.Attachments); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = requireRevisionPhotos(ctx, tx, itemID, target, photos); err != nil {
		return domain.ChangeProposal{}, err
	}
	stmt := contentChangeProposals.UPDATE(contentChangeProposals.HeadRevisionID).
		SET(uuidParam(nextID)).
		WHERE(contentChangeProposals.ID.EQ(uuidParam(input.ProposalID)))
	if _, err = jetExec(ctx, tx, stmt); err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = cancelReviewCheck(ctx, tx, input.ProposalID, headID); err != nil {
		return domain.ChangeProposal{}, err
	}

	return finishProposalWrite(ctx, tx, input.ProposalID, input.AuthorID)
}

func lockProposalEditMaterial(ctx context.Context, tx pgx.Tx, input domain.AppendChangeProposalRevisionInput, newBaseID string) (string, error) {
	// Материал блокируем раньше предложения, как при удалении материала.
	var itemID string
	var status domain.ContentStatus
	var published *string
	var hidden bool
	itemTable := contentItems.AS("i")
	proposalTable := contentChangeProposals.AS("p")
	query := pg.SELECT(itemTable.ID, itemTable.Status, itemTable.PublishedRevisionID, itemTable.ModerationHidden).
		FROM(itemTable.
			INNER_JOIN(proposalTable, proposalTable.ContentItemID.EQ(itemTable.ID))).
		WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
			AND(proposalTable.AuthorID.EQ(uuidParam(input.AuthorID))))
	lock := pg.KEY_SHARE()
	if newBaseID != "" {
		lock = pg.SHARE()
	}
	query.FOR(lock.OF(itemTable))
	err := jetQueryRow(ctx, tx, query).
		Scan(&itemID, &status, &published, &hidden)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", service.ErrProposalNotFound
	}
	if err != nil {
		return "", err
	}
	if hidden {
		return "", service.ErrProposalNotFound
	}
	if newBaseID != "" {
		if status != domain.ContentStatusPublished {
			return "", service.ErrInvalidState
		}
		if stringFromPtr(published) != newBaseID {
			return "", service.ErrMergeConflict
		}
	}

	return itemID, nil
}

func (s *ContentItemStore) CloseChangeProposal(ctx context.Context, id, actorID string) (domain.ChangeProposal, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var headID string
	closeProposal := contentChangeProposals.UPDATE(contentChangeProposals.Status, contentChangeProposals.ClosedAt).
		SET(closedProposalState, pg.NOW()).
		WHERE(contentChangeProposals.ID.EQ(uuidParam(id)).
			AND(contentChangeProposals.AuthorID.EQ(uuidParam(actorID))).
			AND(contentChangeProposals.Status.EQ(openProposalState))).
		RETURNING(contentChangeProposals.HeadRevisionID)
	err = jetQueryRow(ctx, tx, closeProposal).Scan(&headID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, err
	}
	if headID != "" {
		if err = s.retireClosedProposal(ctx, tx, id, headID); err != nil {
			return domain.ChangeProposal{}, err
		}
	}

	return finishProposalWrite(ctx, tx, id, actorID)
}

func (s *ContentItemStore) retireClosedProposal(ctx context.Context, tx pgx.Tx, id, headID string) error {
	if err := cancelReviewCheck(ctx, tx, id, headID); err != nil {
		return err
	}
	if err := retireMergeCandidate(ctx, tx, id); err != nil {
		return err
	}

	return s.retireAttachmentBindings(ctx, tx, id, true)
}

func (s *ContentItemStore) insertProposalRevision(ctx context.Context, tx pgx.Tx, proposalID, id, parentID string, baseID *string,
	ordinal int32, source, message string) error {
	insertRevision := contentChangeProposalRevisions.INSERT(
		contentChangeProposalRevisions.ProposalID,
		contentChangeProposalRevisions.ID,
		contentChangeProposalRevisions.ParentRevisionID,
		contentChangeProposalRevisions.Ordinal,
		contentChangeProposalRevisions.Source,
		contentChangeProposalRevisions.Message,
		contentChangeProposalRevisions.AttachmentsSnapshot,
		contentChangeProposalRevisions.BaseRevisionID,
		contentChangeProposalRevisions.ReviewDueAt,
	).
		VALUES(
			uuidParam(proposalID),
			uuidParam(id),
			uuidParam(nullableString(parentID)),
			pg.CAST(valueParam(ordinal)).AS_INTEGER(),
			pg.Text(source),
			pg.Text(message),
			sqlTrue,
			uuidParam(baseID),
			pg.CASE().WHEN(pg.Bool(s.scheduleReviews)).THEN(statementTime),
		)
	_, err := jetExec(ctx, tx, insertRevision)

	return err
}

func finishProposalWrite(ctx context.Context, tx pgx.Tx, id, actorID string) (domain.ChangeProposal, error) {
	proposal, err := getProposal(ctx, tx, id, actorID, true)
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.ChangeProposal{}, err
	}

	return proposal, nil
}

func getProposal(ctx context.Context, q queryer, id, actorID string, authorOnly bool) (domain.ChangeProposal, error) {
	var proposal domain.ChangeProposal
	var parentID, mergedID *string
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	assetTable := contentAssets.AS("a")

	selectProposal := pg.SELECT(
		proposalTable.ID,
		proposalTable.ContentItemID,
		pg.COALESCE(proposalRevisionTable.BaseRevisionID, proposalTable.BaseRevisionID),
		proposalTable.AuthorID,
		proposalTable.Status,
		proposalTable.CreatedAt,
		proposalTable.ClosedAt,
		proposalTable.MergedRevisionID,
		proposalTable.Status.EQ(openProposalState).
			AND(pg.BoolExp(pg.CASE().WHEN(proposalTable.InitialPublication).THEN(pg.NOT(currentInitialDraft(proposalTable, itemTable))).ELSE(itemTable.Status.NOT_EQ(publishedState).
				OR(itemTable.PublishedRevisionID.IS_DISTINCT_FROM(pg.StringExp(pg.COALESCE(proposalRevisionTable.BaseRevisionID, proposalTable.BaseRevisionID))))))),
		proposalTable.InitialPublication,
		proposalRevisionTable.ID,
		proposalRevisionTable.ParentRevisionID,
		proposalRevisionTable.Ordinal,
		proposalRevisionTable.Source,
		proposalRevisionTable.Message,
		proposalRevisionTable.CreatedAt,
		scalar(pg.SELECT(pg.CustomExpression(
			pg.Token("jsonb_agg("),
			pg.Func(
				"jsonb_build_object",
				pg.NewEnumValue("ID"),
				assetTable.ID,
				pg.NewEnumValue("ContentItemID"),
				assetTable.ContentItemID,
				pg.NewEnumValue("RevisionID"),
				assetTable.ProposalRevisionID,
				pg.NewEnumValue("AssetID"),
				assetTable.AssetID,
				pg.NewEnumValue("Kind"),
				assetTable.Kind,
				pg.NewEnumValue("Title"),
				assetTable.Title,
				pg.NewEnumValue("Position"),
				assetTable.Position,
				pg.NewEnumValue("CreatedAt"),
				assetTable.CreatedAt,
			),
			pg.Token("ORDER BY"),
			assetTable.Position,
			pg.Token(","),
			assetTable.ID,
			pg.Token(")"),
		)).
			FROM(assetTable).
			WHERE(assetTable.ProposalID.EQ(proposalTable.ID).
				AND(assetTable.ProposalRevisionID.EQ(proposalRevisionTable.ID)))),
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID)).
			INNER_JOIN(proposalRevisionTable, proposalRevisionTable.ProposalID.EQ(proposalTable.ID).
				AND(proposalRevisionTable.ID.EQ(proposalTable.HeadRevisionID)))).
		WHERE(proposalTable.ID.EQ(uuidParam(id)).
			AND(pg.NOT(pg.Bool(authorOnly)).
				OR(proposalTable.AuthorID.EQ(uuidParam(actorID)))).
			AND(proposalReader(proposalTable, itemTable, actorID)))
	err := jetQueryRow(ctx, q, selectProposal).Scan(
		&proposal.ID, &proposal.ContentItemID, &proposal.BaseRevisionID, &proposal.AuthorID, &proposal.Status,
		&proposal.CreatedAt, &proposal.ClosedAt, &mergedID, &proposal.BaseOutdated, &proposal.InitialPublication, &proposal.Head.ID, &parentID,
		&proposal.Head.Ordinal, &proposal.Head.Source, &proposal.Head.Message, &proposal.Head.CreatedAt, &proposal.Head.Assets,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposal{}, service.ErrProposalNotFound
	}
	if err != nil {
		return domain.ChangeProposal{}, err
	}
	proposal.Head.ParentRevisionID = stringFromPtr(parentID)
	proposal.MergedRevisionID = stringFromPtr(mergedID)

	return proposal, nil
}
