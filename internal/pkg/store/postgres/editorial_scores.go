package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/adapter/postgres/generated/table"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/pkg/api/activity"
)

var editorialAwards = table.ContentEditorialAwards.FromSchema("")
var editorialUsage = table.ContentEditorialDailyUsage.FromSchema("")
var editorialBalances = table.ContentEditorialBalances.FromSchema("")
var editorialCompensations = table.ContentEditorialCompensations.FromSchema("")

func WithEditorialScores() StoreOption {
	return func(s *ContentItemStore) { s.editorialScores = true }
}

func (s *ContentItemStore) LookupEditorialScores(ctx context.Context, topic string, ids []string) ([]domain.EditorialScore, error) {
	if !domain.ValidEditorialScoreLookup(topic, ids) {
		return nil, domain.ErrEditorialScoreLookup
	}
	if !s.editorialScores {
		return nil, domain.ErrEditorialScoresUnavailable
	}
	stmt := pg.SELECT(editorialBalances.UserID, editorialBalances.Points).FROM(editorialBalances).
		WHERE(editorialBalances.TopicID.EQ(uuidParam(topic)).AND(editorialBalances.UserID.EQ(pg.ANY(uuidArray(ids)))))
	rows, err := jetQuery(ctx, s.db, stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := make(map[string]int64, len(ids))
	for rows.Next() {
		var score domain.EditorialScore
		if err := rows.Scan(&score.UserID, &score.Points); err != nil {
			return nil, err
		}
		found[score.UserID] = score.Points
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := make([]domain.EditorialScore, len(ids))
	for index, id := range ids {
		result[index] = domain.EditorialScore{
			UserID: id,
			Points: found[id],
		}
	}

	return result, nil
}

type editorialAward struct {
	id                  string
	eventID             string
	proposalID          string
	proposalRevisionID  string
	publishedRevisionID string
	topicID             string
	userID              string
	kind                string
	points              int64
	occurredAt          time.Time
}

func (s *ContentItemStore) recordEditorialAwards(ctx context.Context, tx pgx.Tx, events []activity.Event[activity.EditorialContribution]) error {
	if !s.editorialScores {
		return nil
	}
	if len(events) > 4 {
		return domain.ErrEditorialScoresUnavailable
	}
	awards := make([]editorialAward, 0, len(events))
	for _, event := range events {
		payload := event.Payload
		award := editorialAward{
			id:                  uuid.NewString(),
			eventID:             event.EventID,
			proposalID:          payload.ProposalID,
			proposalRevisionID:  payload.ProposalRevisionID,
			publishedRevisionID: event.RevisionID,
			topicID:             payload.TopicID,
			userID:              payload.AuthorID,
			kind:                "contribution",
			points:              10,
			occurredAt:          event.OccurredAt.UTC(),
		}
		if event.EventType == activity.ReviewAccepted {
			if payload.ReviewerID == payload.AuthorID {
				continue
			}
			award.userID, award.kind, award.points = payload.ReviewerID, "review", 5
		} else if event.EventType != activity.ContributionMerged {
			return domain.ErrEditorialScoresUnavailable
		}
		if !domain.ValidEditorialScoreLookup(award.topicID, []string{award.userID}) || award.occurredAt.IsZero() {
			return domain.ErrEditorialScoresUnavailable
		}
		awards = append(awards, award)
	}
	slices.SortFunc(awards, func(a, b editorialAward) int {
		if order := strings.Compare(a.userID, b.userID); order != 0 {
			return order
		}

		return strings.Compare(a.kind, b.kind)
	})

	return recordEditorialBatch(ctx, tx, awards)
}

func recordEditorialBatch(ctx context.Context, tx pgx.Tx, awards []editorialAward) error {
	if len(awards) == 0 {
		return nil
	}
	first := awards[0]
	byUser := make(map[string]editorialAward, len(awards))
	ids := make([]string, 0, len(awards))
	for _, award := range awards {
		if _, duplicate := byUser[award.userID]; duplicate || award.proposalID != first.proposalID ||
			award.proposalRevisionID != first.proposalRevisionID || award.publishedRevisionID != first.publishedRevisionID || award.topicID != first.topicID {
			return domain.ErrEditorialScoresUnavailable
		}
		byUser[award.userID] = award
		ids = append(ids, award.userID)
	}
	rows, err := jetQuery(ctx, tx, pg.SELECT(editorialAwards.UserID, editorialAwards.Kind, editorialAwards.TopicID,
		editorialAwards.ProposalRevisionID, editorialAwards.PublishedRevisionID).FROM(editorialAwards).
		WHERE(editorialAwards.ProposalID.EQ(uuidParam(first.proposalID)).AND(editorialAwards.UserID.EQ(pg.ANY(uuidArray(ids))))).LIMIT(5))
	if err != nil {
		return err
	}
	type knownAward struct {
		User        string
		Kind        string
		Topic       string
		Revision    string
		Publication string
	}
	known, err := pgx.CollectRows(rows, pgx.RowToStructByPos[knownAward])
	if err != nil {
		return err
	}
	for _, old := range known {
		award, ok := byUser[old.User]
		if !ok || old.Kind != award.kind || old.Topic != award.topicID || old.Revision != award.proposalRevisionID || old.Publication != award.publishedRevisionID {
			return domain.ErrEditorialScoresUnavailable
		}
		delete(byUser, old.User)
	}
	if len(byUser) == 0 {
		return nil
	}
	newIDs, eventIDs, users, kinds := make([]string, 0, len(byUser)), make([]string, 0, len(byUser)), make([]string, 0, len(byUser)), make([]string, 0, len(byUser))
	amounts, stamps := make([]int64, 0, len(byUser)), make([]time.Time, 0, len(byUser))
	for _, award := range awards {
		if _, needed := byUser[award.userID]; !needed {
			continue
		}
		newIDs, eventIDs = append(newIDs, award.id), append(eventIDs, award.eventID)
		users, kinds = append(users, award.userID), append(kinds, award.kind)
		amounts, stamps = append(amounts, award.points), append(stamps, award.occurredAt)
	}
	values := pg.SELECT(pg.Func("unnest", uuidArray(newIDs)), pg.Func("unnest", uuidArray(eventIDs)), pg.Func("unnest", uuidArray(users)),
		pg.Func("unnest", textArray(kinds)), pg.Func("unnest", pg.CAST(valueParam(amounts)).AS("bigint[]")),
		pg.Func("unnest", pg.CAST(valueParam(stamps)).AS("date[]")), pg.Func("unnest", pg.CAST(valueParam(stamps)).AS("timestamptz[]")))
	id, eventID, user, kind := pg.StringColumn("award_id"), pg.StringColumn("event_id"), pg.StringColumn("user_id"), pg.StringColumn("kind")
	amount, day, occurred := pg.IntegerColumn("points"), pg.DateColumn("award_day"), pg.TimestampzColumn("occurred_at")
	input := pg.CTE("score_input", id, eventID, user, kind, amount, day, occurred).AS(values)
	slotUser, slotKind, slotDay := pg.StringColumn("slot_user"), pg.StringColumn("slot_kind"), pg.DateColumn("slot_day")
	cap := pg.CASE(editorialUsage.Kind).WHEN(pg.Text("contribution")).THEN(sqlTwo).ELSE(pg.Int64(3))
	slot := pg.CTE("score_slot", slotUser, slotKind, slotDay).AS(
		editorialUsage.INSERT(editorialUsage.UserID, editorialUsage.Kind, editorialUsage.AwardDay, editorialUsage.Used).
			QUERY(pg.SELECT(user.From(input), kind.From(input), day.From(input), sqlOne).FROM(input).
				ORDER_BY(user.From(input).ASC(), kind.From(input).ASC(), day.From(input).ASC())).
			ON_CONFLICT(editorialUsage.UserID, editorialUsage.Kind, editorialUsage.AwardDay).
			DO_UPDATE(pg.SET(editorialUsage.Used.SET(editorialUsage.Used.ADD(sqlOne))).WHERE(editorialUsage.Used.LT(pg.IntExp(cap)))).
			RETURNING(editorialUsage.UserID, editorialUsage.Kind, editorialUsage.AwardDay))
	available := slotUser.From(slot).IS_NOT_NULL()
	points := pg.CASE().WHEN(available).THEN(amount.From(input)).ELSE(sqlZero)
	reason := pg.CASE().WHEN(available).THEN(pg.Text("awarded")).ELSE(pg.Text("daily_limit"))
	matchesSlot := pg.AND(user.From(input).EQ(slotUser.From(slot)), kind.From(input).EQ(slotKind.From(slot)), day.From(input).EQ(slotDay.From(slot)))
	created := pg.CTE("score_award", pg.StringColumn("topic_id"), pg.StringColumn("user_id"), pg.IntegerColumn("points")).AS(
		editorialAwards.INSERT(editorialAwards.ID, editorialAwards.EventID, editorialAwards.ProposalID,
			editorialAwards.ProposalRevisionID, editorialAwards.PublishedRevisionID, editorialAwards.TopicID,
			editorialAwards.UserID, editorialAwards.Kind, editorialAwards.PolicyVersion, editorialAwards.OccurredAt,
			editorialAwards.AwardDay, editorialAwards.Points, editorialAwards.Reason).
			QUERY(pg.SELECT(id.From(input), eventID.From(input), uuidParam(first.proposalID), uuidParam(first.proposalRevisionID),
				uuidParam(first.publishedRevisionID), uuidParam(first.topicID), user.From(input), kind.From(input), pg.Text("v1"),
				occurred.From(input), day.From(input), points, reason).
				FROM(input.LEFT_JOIN(slot, matchesSlot))).
			RETURNING(editorialAwards.TopicID, editorialAwards.UserID, editorialAwards.Points))
	update := pg.WITH(input, slot, created)(editorialBalances.INSERT(editorialBalances.TopicID, editorialBalances.UserID, editorialBalances.Points).
		QUERY(pg.SELECT(pg.StringColumn("topic_id").From(created), pg.StringColumn("user_id").From(created), pg.IntegerColumn("points").From(created)).
			FROM(created).WHERE(pg.IntegerColumn("points").From(created).GT(sqlZero)).ORDER_BY(pg.StringColumn("user_id").From(created).ASC())).
		ON_CONFLICT(editorialBalances.TopicID, editorialBalances.UserID).
		DO_UPDATE(pg.SET(editorialBalances.Points.SET(editorialBalances.Points.ADD(editorialBalances.EXCLUDED.Points)))))
	_, err = jetExec(ctx, tx, update)

	return err
}

func (s *ContentItemStore) revokeEditorialRevision(ctx context.Context, tx pgx.Tx, revisionID string) error {
	if !s.editorialScores {
		return nil
	}
	rows, err := jetQuery(ctx, tx, pg.SELECT(editorialAwards.ID, editorialAwards.TopicID, editorialAwards.UserID, editorialAwards.Points).
		FROM(editorialAwards).WHERE(editorialAwards.PublishedRevisionID.EQ(uuidParam(revisionID))).
		ORDER_BY(editorialAwards.UserID.ASC(), editorialAwards.Kind.ASC()).LIMIT(5))
	if err != nil {
		return err
	}
	type reversal struct {
		ID      string
		TopicID string
		UserID  string
		Points  int64
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reversal])
	if err != nil {
		return err
	}
	if len(items) > 4 {
		return domain.ErrEditorialScoresUnavailable
	}
	for _, item := range items {
		var id string
		insert := editorialCompensations.INSERT(editorialCompensations.AwardID, editorialCompensations.EventID,
			editorialCompensations.Reason, editorialCompensations.OccurredAt).
			VALUES(uuidParam(item.ID), randomUUID, pg.Text("publication_rolled_back"), clockTime).
			ON_CONFLICT(editorialCompensations.AwardID).DO_NOTHING().RETURNING(editorialCompensations.AwardID)
		if err := jetQueryRow(ctx, tx, insert).Scan(&id); errors.Is(err, pgx.ErrNoRows) {
			continue
		} else if err != nil {
			return err
		}
		if item.Points == 0 {
			continue
		}
		update := editorialBalances.UPDATE(editorialBalances.Points).SET(editorialBalances.Points.SUB(pg.Int64(item.Points))).
			WHERE(pg.AND(editorialBalances.TopicID.EQ(uuidParam(item.TopicID)), editorialBalances.UserID.EQ(uuidParam(item.UserID)),
				editorialBalances.Points.GT_EQ(pg.Int64(item.Points))))
		tag, err := jetExec(ctx, tx, update)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.ErrEditorialScoresUnavailable
		}
	}

	return nil
}
