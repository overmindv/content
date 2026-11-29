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

func (s *ContentItemStore) CreateReviewThread(ctx context.Context, input domain.CreateReviewThreadInput) (domain.ReviewThread, error) {
	return writeReview(ctx, s, input.ReviewActor, func(tx pgx.Tx, _ reviewScope) (domain.ReviewThread, error) {
		var validLine bool
		revision := pg.SELECT(pg.BoolExp(pg.CASE().WHEN(pg.CAST(valueParam(input.LineNumber)).AS_INTEGER().EQ(sqlZero)).THEN(sqlTrue).ELSE(pg.CAST(valueParam(input.LineNumber)).AS_INTEGER().BETWEEN(sqlOne, pg.OCTET_LENGTH(contentChangeProposalRevisions.Source).SUB(pg.OCTET_LENGTH(pg.REPLACE(contentChangeProposalRevisions.Source, pg.StringExp(pg.Func("chr", pg.RawInt("10"))), pg.NewEnumValue("")))).ADD(pg.IntExp(pg.CASE().WHEN(contentChangeProposalRevisions.Source.NOT_EQ(pg.NewEnumValue("")).
			AND(pg.RIGHT(contentChangeProposalRevisions.Source, sqlOne).NOT_EQ(pg.StringExp(pg.Func("chr", pg.RawInt("10")))))).THEN(sqlOne).ELSE(sqlZero))))))).
			FROM(contentChangeProposalRevisions).
			WHERE(contentChangeProposalRevisions.ProposalID.EQ(uuidParam(input.ProposalID)).
				AND(contentChangeProposalRevisions.ID.EQ(uuidParam(input.RevisionID))))
		err := jetQueryRow(ctx, tx, revision).Scan(&validLine)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ReviewThread{}, service.ErrProposalRevisionNotFound
		}
		if err != nil {
			return domain.ReviewThread{}, err
		}
		if !validLine {
			return domain.ReviewThread{}, validator.Error{Message: "line_number is outside the revision"}
		}
		insert := contentChangeReviewThreads.INSERT(
			contentChangeReviewThreads.ProposalID,
			contentChangeReviewThreads.RevisionID,
			contentChangeReviewThreads.LineNumber,
			contentChangeReviewThreads.AuthorID,
			contentChangeReviewThreads.Body,
		).
			VALUES(
				uuidParam(input.ProposalID),
				uuidParam(input.RevisionID),
				pg.CAST(valueParam(input.LineNumber)).AS_INTEGER(),
				uuidParam(input.ActorID),
				pg.Text(input.Body),
			).
			RETURNING(
				contentChangeReviewThreads.ID,
				contentChangeReviewThreads.RevisionID,
				contentChangeReviewThreads.LineNumber,
				contentChangeReviewThreads.AuthorID,
				contentChangeReviewThreads.Body,
				contentChangeReviewThreads.CreatedAt,
				contentChangeReviewThreads.ResolvedAt,
				contentChangeReviewThreads.ResolvedBy,
			)

		return scanReviewThread(jetQueryRow(ctx, tx, insert))
	})
}

func (s *ContentItemStore) ReplyToReviewThread(ctx context.Context, ref domain.ReviewThreadRef, body string) (domain.ReviewReply, error) {
	return writeReview(ctx, s, ref.ReviewActor, func(tx pgx.Tx, _ reviewScope) (domain.ReviewReply, error) {
		insert := contentChangeReviewReplies.INSERT(contentChangeReviewReplies.ThreadID, contentChangeReviewReplies.AuthorID, contentChangeReviewReplies.Body).
			QUERY(pg.SELECT(contentChangeReviewThreads.ID, uuidParam(ref.ActorID), pg.Text(body)).
				FROM(contentChangeReviewThreads).
				WHERE(contentChangeReviewThreads.ProposalID.EQ(uuidParam(ref.ProposalID)).
					AND(contentChangeReviewThreads.ID.EQ(pg.Int64(ref.ThreadID))))).
			RETURNING(
				contentChangeReviewReplies.ID,
				contentChangeReviewReplies.AuthorID,
				contentChangeReviewReplies.Body,
				contentChangeReviewReplies.CreatedAt,
			)
		reply, err := scanReviewReply(jetQueryRow(ctx, tx, insert))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ReviewReply{}, service.ErrReviewThreadNotFound
		}

		return reply, err
	})
}

func (s *ContentItemStore) SetReviewThreadResolved(ctx context.Context, ref domain.ReviewThreadRef, resolved bool) (domain.ReviewThread, error) {
	return writeReview(ctx, s, ref.ReviewActor, func(tx pgx.Tx, scope reviewScope) (domain.ReviewThread, error) {
		isAuthor := ref.ActorID == scope.author || ref.ActorID == scope.owner
		update := contentChangeReviewThreads.UPDATE(contentChangeReviewThreads.ResolvedAt, contentChangeReviewThreads.ResolvedBy).
			SET(pg.CASE().WHEN(pg.Bool(resolved)).THEN(pg.COALESCE(contentChangeReviewThreads.ResolvedAt, pg.NOW())), pg.CASE().WHEN(pg.Bool(resolved)).THEN(pg.COALESCE(contentChangeReviewThreads.ResolvedBy, uuidParam(ref.ActorID)))).
			WHERE(contentChangeReviewThreads.ProposalID.EQ(uuidParam(ref.ProposalID)).
				AND(contentChangeReviewThreads.ID.EQ(pg.Int64(ref.ThreadID))).
				AND(contentChangeReviewThreads.AuthorID.EQ(uuidParam(ref.ActorID)).
					OR(pg.Bool(isAuthor)))).
			RETURNING(
				contentChangeReviewThreads.ID,
				contentChangeReviewThreads.RevisionID,
				contentChangeReviewThreads.LineNumber,
				contentChangeReviewThreads.AuthorID,
				contentChangeReviewThreads.Body,
				contentChangeReviewThreads.CreatedAt,
				contentChangeReviewThreads.ResolvedAt,
				contentChangeReviewThreads.ResolvedBy,
			)
		thread, err := scanReviewThread(jetQueryRow(ctx, tx, update))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ReviewThread{}, service.ErrReviewThreadNotFound
		}

		return thread, err
	})
}

func (s *ContentItemStore) ListReviewThreads(ctx context.Context, input domain.ReviewPageInput) (domain.ReviewPage[domain.ReviewThread], error) {
	if _, err := loadReviewScope(ctx, s.db, input.ReviewActor, false); err != nil {
		return domain.ReviewPage[domain.ReviewThread]{}, err
	}
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")

	query := pg.SELECT(
		contentChangeReviewThreads.ID,
		contentChangeReviewThreads.RevisionID,
		contentChangeReviewThreads.LineNumber,
		contentChangeReviewThreads.AuthorID,
		contentChangeReviewThreads.Body,
		contentChangeReviewThreads.CreatedAt,
		contentChangeReviewThreads.ResolvedAt,
		contentChangeReviewThreads.ResolvedBy,
	).
		FROM(contentChangeReviewThreads).
		WHERE(contentChangeReviewThreads.ProposalID.EQ(uuidParam(input.ProposalID)).
			AND(contentChangeReviewThreads.ID.GT(pg.Int64(input.AfterID))).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(proposalTable.
					INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID))).
				WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
					AND(proposalReader(proposalTable, itemTable, input.ActorID)))))).
		ORDER_BY(contentChangeReviewThreads.ID.ASC()).FETCH_FIRST(pg.Int(int64(input.PageSize + 1))).ROWS_ONLY()
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return domain.ReviewPage[domain.ReviewThread]{}, err
	}

	return collectReviewPage(rows, input.PageSize, scanReviewThread, func(t domain.ReviewThread) int64 { return t.ID })
}

func (s *ContentItemStore) ListReviewReplies(ctx context.Context, input domain.ReviewReplyPageInput) (domain.ReviewPage[domain.ReviewReply], error) {
	if _, err := loadReviewScope(ctx, s.db, input.ReviewActor, false); err != nil {
		return domain.ReviewPage[domain.ReviewReply]{}, err
	}
	var threadID int64
	proposalTable := contentChangeProposals.AS("p")
	itemTable := contentItems.AS("i")

	threadQuery := pg.SELECT(contentChangeReviewThreads.ID).
		FROM(contentChangeReviewThreads).
		WHERE(contentChangeReviewThreads.ProposalID.EQ(uuidParam(input.ProposalID)).
			AND(contentChangeReviewThreads.ID.EQ(pg.Int64(input.ThreadID))).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(proposalTable.
					INNER_JOIN(itemTable, itemTable.ID.EQ(proposalTable.ContentItemID))).
				WHERE(proposalTable.ID.EQ(uuidParam(input.ProposalID)).
					AND(proposalReader(proposalTable, itemTable, input.ActorID))))))
	err := jetQueryRow(ctx, s.db, threadQuery).Scan(&threadID)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ReviewPage[domain.ReviewReply]{}, service.ErrReviewThreadNotFound
	}
	if err != nil {
		return domain.ReviewPage[domain.ReviewReply]{}, err
	}
	proposalTableForQuery := contentChangeProposals.AS("p")
	itemTableForQuery := contentItems.AS("i")

	query := pg.SELECT(
		contentChangeReviewReplies.ID,
		contentChangeReviewReplies.AuthorID,
		contentChangeReviewReplies.Body,
		contentChangeReviewReplies.CreatedAt,
	).
		FROM(contentChangeReviewReplies).
		WHERE(contentChangeReviewReplies.ThreadID.EQ(pg.Int64(threadID)).
			AND(contentChangeReviewReplies.ID.GT(pg.Int64(input.AfterID))).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(proposalTableForQuery.
					INNER_JOIN(itemTableForQuery, itemTableForQuery.ID.EQ(proposalTableForQuery.ContentItemID))).
				WHERE(proposalTableForQuery.ID.EQ(uuidParam(input.ProposalID)).
					AND(proposalReader(proposalTableForQuery, itemTableForQuery, input.ActorID)))))).
		ORDER_BY(contentChangeReviewReplies.ID.ASC()).FETCH_FIRST(pg.Int(int64(input.PageSize + 1))).ROWS_ONLY()
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return domain.ReviewPage[domain.ReviewReply]{}, err
	}

	return collectReviewPage(rows, input.PageSize, scanReviewReply, func(r domain.ReviewReply) int64 { return r.ID })
}

func collectReviewPage[T any](rows pgx.Rows, size int32, scan func(scanner) (T, error), id func(T) int64) (domain.ReviewPage[T], error) {
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (T, error) { return scan(row) })
	if err != nil {
		return domain.ReviewPage[T]{}, err
	}
	page := domain.ReviewPage[T]{Items: items}
	if len(items) > int(size) {
		page.Items = items[:size]
		page.NextAfterID = id(page.Items[len(page.Items)-1])
	}

	return page, nil
}

func scanReviewThread(row scanner) (domain.ReviewThread, error) {
	var thread domain.ReviewThread
	var resolvedBy *string
	err := row.Scan(&thread.ID, &thread.RevisionID, &thread.LineNumber, &thread.AuthorID, &thread.Body, &thread.CreatedAt, &thread.ResolvedAt, &resolvedBy)
	thread.ResolvedBy = stringFromPtr(resolvedBy)

	return thread, err
}

func scanReviewReply(row scanner) (domain.ReviewReply, error) {
	var reply domain.ReviewReply
	err := row.Scan(&reply.ID, &reply.AuthorID, &reply.Body, &reply.CreatedAt)

	return reply, err
}
