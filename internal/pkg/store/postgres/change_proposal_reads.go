package postgres

import (
	"context"
	"errors"
	"math"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/adapter/postgres/generated/table"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
)

func proposalReader(proposal *table.ContentChangeProposalsTable, item *table.ContentItemsTable, actorID string) pg.BoolExpression {
	assignment := contentChangeReviewAssignments
	revision := contentChangeProposalRevisions.AS("verified")
	actor := uuidParam(actorID)
	verifiedReviewer := pg.EXISTS(pg.SELECT(sqlOne).
		FROM(assignment.INNER_JOIN(revision, revision.ProposalID.EQ(assignment.ProposalID).
			AND(revision.ID.EQ(assignment.RevisionID)))).
		WHERE(assignment.ProposalID.EQ(proposal.ID).
			AND(assignment.RevisionID.EQ(proposal.HeadRevisionID)).
			AND(assignment.ReviewerID.EQ(actor)).
			AND(assignment.RevokedAt.IS_NULL()).
			AND(revision.ReviewVerifiedUntil.GT(statementTime))))
	reviewerMayRead := proposal.Status.EQ(openProposalState).
		AND(pg.NOT(proposal.InitialPublication).OR(currentInitialDraft(proposal, item))).
		AND(verifiedReviewer)

	return item.CreatedBy.EQ(actor).
		OR(pg.NOT(item.ModerationHidden).AND(proposal.AuthorID.EQ(actor).OR(reviewerMayRead)))
}

func currentInitialDraft(proposal *table.ContentChangeProposalsTable, item *table.ContentItemsTable) pg.BoolExpression {
	return item.Status.EQ(draftState).
		AND(item.PublishedRevisionID.IS_NULL()).
		AND(item.CurrentRevisionID.IS_NOT_DISTINCT_FROM(proposal.BaseRevisionID)).
		AND(item.CreatedBy.EQ(proposal.AuthorID))
}

func activeReviewTarget(proposal *table.ContentChangeProposalsTable, item *table.ContentItemsTable) pg.BoolExpression {
	published := pg.NOT(proposal.InitialPublication).AND(item.Status.EQ(publishedState))
	initial := proposal.InitialPublication.AND(currentInitialDraft(proposal, item))

	return pg.NOT(item.ModerationHidden).AND(published.OR(initial))
}

func (s *ContentItemStore) ListChangeProposalHistory(ctx context.Context, input domain.ChangeProposalHistoryInput) (domain.ChangeProposalHistory, error) {
	var lastOrdinal int32 = math.MaxInt32
	if input.BeforeOrdinal != 0 {
		lastOrdinal = input.BeforeOrdinal - 1
	}
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	rPage := pg.LATERAL(pg.SELECT(
		contentChangeProposalRevisions.ID.AS("id"),
		contentChangeProposalRevisions.ParentRevisionID.AS("parent_revision_id"),
		contentChangeProposalRevisions.BaseRevisionID.AS("base_revision_id"),
		contentChangeProposalRevisions.Ordinal.AS("ordinal"),
		contentChangeProposalRevisions.Message.AS("message"),
		contentChangeProposalRevisions.CreatedAt.AS("created_at"),
	).
		FROM(contentChangeProposalRevisions).
		WHERE(contentChangeProposalRevisions.ProposalID.EQ(proposalTable.ID).
			AND(contentChangeProposalRevisions.Ordinal.LT_EQ(pg.CAST(valueParam(lastOrdinal)).AS_INTEGER()))).
		ORDER_BY(contentChangeProposalRevisions.Ordinal.DESC()).FETCH_FIRST(pg.Int(int64(input.PageSize + 1))).ROWS_ONLY()).AS("r")

	query := pg.SELECT(
		proposalTable.AuthorID,
		pg.COALESCE(pg.StringColumn("base_revision_id").From(rPage), proposalTable.BaseRevisionID),
		pg.StringColumn("id").From(rPage),
		pg.StringColumn("parent_revision_id").From(rPage),
		pg.IntegerColumn("ordinal").From(rPage),
		pg.StringColumn("message").From(rPage),
		pg.TimestampzColumn("created_at").From(rPage),
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID)).
			LEFT_JOIN(rPage, sqlTrue)).
		WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
			AND(proposalReader(proposalTable, itemTable, input.ActorID))).
		ORDER_BY(pg.IntegerColumn("ordinal").From(rPage).DESC())
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return domain.ChangeProposalHistory{}, err
	}
	defer rows.Close()

	page := domain.ChangeProposalHistory{
		Entries: make([]domain.ChangeProposalHistoryEntry, 0, input.PageSize),
	}
	found := false
	for rows.Next() {
		found = true
		var entry domain.ChangeProposalHistoryEntry
		var id, parentID, message *string
		var ordinal *int32
		var createdAt *time.Time
		if err = rows.Scan(&entry.AuthorID, &entry.BaseRevisionID, &id, &parentID, &ordinal, &message, &createdAt); err != nil {
			return domain.ChangeProposalHistory{}, err
		}
		if id == nil {
			continue
		}
		if len(page.Entries) == int(input.PageSize) {
			page.NextBeforeOrdinal = page.Entries[len(page.Entries)-1].Ordinal

			break
		}
		entry.ID, entry.ParentRevisionID, entry.Message = *id, stringFromPtr(parentID), *message
		entry.Ordinal, entry.CreatedAt = *ordinal, *createdAt
		page.Entries = append(page.Entries, entry)
	}
	if err = rows.Err(); err != nil {
		return domain.ChangeProposalHistory{}, err
	}
	if !found {
		return domain.ChangeProposalHistory{}, service.ErrProposalNotFound
	}

	return page, nil
}

func (s *ContentItemStore) GetChangeProposalDiffSources(ctx context.Context, input domain.ChangeProposalDiffInput) (domain.ChangeProposalDiffSources, error) {
	var baseID, revisionID, base, source *string
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")
	proposalRevisionTable := contentChangeProposalRevisions.AS("r")
	baseRevisionTable := contentRevisions.AS("b")

	query := pg.SELECT(
		baseRevisionTable.ID,
		proposalRevisionTable.ID,
		pg.CASE().WHEN(pg.OCTET_LENGTH(baseRevisionTable.Source).LT_EQ(pg.CAST(valueParam(validator.MaxSourceBytes)).AS_INTEGER())).THEN(baseRevisionTable.Source),
		pg.CASE().WHEN(pg.OCTET_LENGTH(proposalRevisionTable.Source).LT_EQ(pg.CAST(valueParam(validator.MaxSourceBytes)).AS_INTEGER())).THEN(proposalRevisionTable.Source),
	).
		FROM(proposalTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID)).
			LEFT_JOIN(proposalRevisionTable, proposalRevisionTable.ProposalID.EQ(proposalTable.ID).
				AND(proposalRevisionTable.ID.EQ(pg.StringExp(pg.COALESCE(uuidParam(nullableString(input.RevisionID)), proposalTable.HeadRevisionID))))).
			LEFT_JOIN(baseRevisionTable, baseRevisionTable.ID.EQ(pg.StringExp(pg.COALESCE(proposalRevisionTable.BaseRevisionID, proposalTable.BaseRevisionID))).
				AND(baseRevisionTable.ContentItemID.EQ(proposalTable.ContentItemID)))).
		WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
			AND(proposalReader(proposalTable, itemTable, input.ActorID)))
	err := jetQueryRow(ctx, s.db, query).
		Scan(&baseID, &revisionID, &base, &source)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ChangeProposalDiffSources{}, service.ErrProposalNotFound
	}
	if err != nil {
		return domain.ChangeProposalDiffSources{}, err
	}
	if baseID == nil || revisionID == nil {
		return domain.ChangeProposalDiffSources{}, service.ErrProposalRevisionNotFound
	}

	return domain.ChangeProposalDiffSources{
		BaseRevisionID: *baseID,
		RevisionID:     *revisionID,
		BaseSource:     stringFromPtr(base),
		Source:         stringFromPtr(source),
		Oversized:      base == nil || source == nil,
	}, nil
}
