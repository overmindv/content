package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/pkg/api/activity"
)

func (s *ContentItemStore) enqueueEditorialActivity(
	ctx context.Context,
	tx pgx.Tx,
	item domain.ContentItem,
	version int64,
	proposalID string,
	proposal proposalMerge,
	review domain.ReviewRevisionStatus,
	changedBytes *int,
) error {
	topic := s.activity.contribution
	if topic == "" && !s.editorialScores {
		return nil
	}
	payload := activity.EditorialContribution{
		ProposalID:         proposalID,
		ProposalRevisionID: proposal.headID,
		AuthorID:           proposal.authorID,
		TopicID:            review.TopicID,
		ChangedTextBytes:   changedBytes,
	}
	events := make([]activity.Event[activity.EditorialContribution], 0, 1+len(review.Assignments))
	events = append(events, newActivity(activity.ContributionMerged, item.ID, item.PublishedRevisionID, version, payload))
	for _, assignment := range review.Assignments {
		if assignment.Decision == "" || assignment.ReviewerID == proposal.authorID {
			continue
		}
		payload.ReviewerID, payload.Decision = assignment.ReviewerID, string(assignment.Decision)
		events = append(events, newActivity(activity.ReviewAccepted, item.ID, item.PublishedRevisionID, version, payload))
	}
	if err := s.recordEditorialAwards(ctx, tx, events); err != nil {
		return err
	}
	if topic == "" {
		return nil
	}
	ids, values := make([]string, len(events)), make([][]byte, len(events))
	for index, event := range events {
		value, err := json.Marshal(event)
		if err != nil {
			return err
		}
		ids[index], values[index] = event.EventID, value
	}
	eventTable := pg.SELECT(
		pg.Func("unnest", uuidArray(ids)).AS("id"),
		pg.Func("unnest", pg.ArrayExp[pg.ByteaExpression](pg.CAST(valueParam(values)).AS("bytea[]"))).AS("value"),
	).AsTable("event")
	insert := outbox.INSERT(outbox.ID, outbox.Topic, outbox.MessageKey, outbox.MessageValue).
		QUERY(pg.SELECT(pg.StringColumn("id").From(eventTable), pg.Text(topic), pg.Text(item.ID), pg.ByteaColumn("value").From(eventTable)).
			FROM(eventTable))
	if _, err := jetExec(ctx, tx, insert); err != nil {
		return fmt.Errorf("enqueue editorial activity: %w", err)
	}

	return nil
}

// changedEditorialBytes считает байты между общим началом и концом двух версий.
func changedEditorialBytes(base, proposed string) int {
	for len(base) > 0 && len(proposed) > 0 && base[0] == proposed[0] {
		base, proposed = base[1:], proposed[1:]
	}
	for len(base) > 0 && len(proposed) > 0 && base[len(base)-1] == proposed[len(proposed)-1] {
		base, proposed = base[:len(base)-1], proposed[:len(proposed)-1]
	}

	return len(base) + len(proposed)
}
