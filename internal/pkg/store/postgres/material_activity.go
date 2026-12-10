package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
	"github.com/overmindv/content/pkg/api/activity"
)

type activityTopics struct {
	material     string
	learning     string
	contribution string
}

func WithMaterialActivity(material, learning string) StoreOption {
	return func(s *ContentItemStore) {
		s.activity.material, s.activity.learning = material, learning
	}
}

func WithEditorialActivity(topic string) StoreOption {
	return func(s *ContentItemStore) {
		s.activity.contribution = topic
	}
}

func (s *ContentItemStore) recordMaterialState(ctx context.Context, tx pgx.Tx, item domain.ContentItem, tombstone bool) (int64, error) {
	kind := activity.MaterialPublished
	if tombstone {
		kind = activity.MaterialArchived
	}

	return s.recordMaterialEvent(ctx, tx, item, kind, activity.MaterialState{
		Tombstone: tombstone,
	})
}

func (s *ContentItemStore) recordMaterialEvent(
	ctx context.Context, tx pgx.Tx, item domain.ContentItem, kind string, state activity.MaterialState,
) (int64, error) {
	var metadata []byte
	if !state.Tombstone {
		state.Metadata = &activity.ResourceMetadata{
			Title:    resourceTitle(item.Title),
			Type:     string(item.Type),
			TopicIDs: []string{},
		}
		if item.CurrentRevision != nil {
			state.Metadata.Format = string(item.CurrentRevision.Format)
		}
		if item.Learning != nil {
			state.Metadata.TopicIDs = append(state.Metadata.TopicIDs, item.Learning.TopicIDs...)
			state.Metadata.EstimatedMinutes = item.Learning.EstimatedMinutes
		}
		var err error
		metadata, err = json.Marshal(state.Metadata)
		if err != nil {
			return 0, err
		}
	}

	// Advancing the clock in this transaction keeps the snapshot watermark commit-ordered.
	var version int64
	var occurredAt *time.Time
	emit := s.activity.material != ""
	nextCTE := pg.CTE("next", pg.IntegerColumn("watermark")).AS(contentCatalogClock.UPDATE(contentCatalogClock.Watermark).
		SET(contentCatalogClock.Watermark.ADD(sqlOne)).
		WHERE(contentCatalogClock.Singleton).
		RETURNING(contentCatalogClock.Watermark))
	materialCTE := pg.CTE("material").AS(contentCatalogMaterials.INSERT(contentCatalogMaterials.MaterialID, contentCatalogMaterials.FirstVersion).
		QUERY(pg.SELECT(uuidParam(item.ID), pg.IntegerColumn("watermark").From(nextCTE)).
			FROM(nextCTE)).
		ON_CONFLICT().DO_NOTHING())
	record := pg.WITH(nextCTE, materialCTE)(contentCatalogVersions.INSERT(
		contentCatalogVersions.MaterialID,
		contentCatalogVersions.Version,
		contentCatalogVersions.RevisionID,
		contentCatalogVersions.Tombstone,
		contentCatalogVersions.Metadata,
		contentCatalogVersions.ActivityOccurredAt,
	).
		QUERY(pg.SELECT(
			uuidParam(item.ID),
			pg.IntegerColumn("watermark").From(nextCTE),
			uuidParam(item.PublishedRevisionID),
			pg.Bool(state.Tombstone),
			pg.StringExp(pg.CAST(valueParam(metadata)).AS("jsonb")),
			pg.CASE().WHEN(pg.Bool(emit)).THEN(clockTime),
		).
			FROM(nextCTE)).
		RETURNING(contentCatalogVersions.Version, contentCatalogVersions.ActivityOccurredAt))
	if err := jetQueryRow(ctx, tx, record).Scan(&version, &occurredAt); err != nil {
		return 0, fmt.Errorf("record material state: %w", err)
	}
	if occurredAt == nil {
		return version, nil
	}

	event := activity.Event[activity.MaterialState]{
		EventID:          uuid.NewString(),
		EventType:        kind,
		SchemaVersion:    activity.SchemaVersion,
		OccurredAt:       occurredAt.UTC(),
		AggregateID:      item.ID,
		AggregateVersion: version,
		RevisionID:       item.PublishedRevisionID,
		Payload:          state,
	}

	return version, s.enqueueActivity(ctx, tx, s.activity.material, event.EventID, event.AggregateID, event)
}

func resourceTitle(title string) string {
	title = strings.TrimSpace(title)
	size := 0
	for index := range title {
		if size == 256 {
			return title[:index]
		}
		size++
	}

	return title
}

func newActivity[T any](kind, materialID, revisionID string, version int64, payload T) activity.Event[T] {
	return activity.Event[T]{
		EventID:          uuid.NewString(),
		EventType:        kind,
		SchemaVersion:    activity.SchemaVersion,
		OccurredAt:       time.Now().UTC(),
		AggregateID:      materialID,
		AggregateVersion: version,
		RevisionID:       revisionID,
		Payload:          payload,
	}
}

func (s *ContentItemStore) enqueueActivity(ctx context.Context, tx pgx.Tx, topic, eventID, key string, event any) error {
	if topic == "" {
		return nil
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	stmt := outbox.INSERT(outbox.ID, outbox.Topic, outbox.MessageKey, outbox.MessageValue).
		VALUES(uuidParam(eventID), pg.Text(topic), pg.Text(key), pg.Bytea(payload))
	if _, err = jetExec(ctx, tx, stmt); err != nil {
		return fmt.Errorf("enqueue material activity: %w", err)
	}

	return nil
}

func (s *ContentItemStore) SnapshotMaterials(ctx context.Context, input domain.MaterialSnapshotInput) (domain.MaterialSnapshot, error) {
	var watermark int64
	stmt := pg.SELECT(contentCatalogClock.Watermark).
		FROM(contentCatalogClock).
		WHERE(contentCatalogClock.Singleton)
	if err := jetQueryRow(ctx, s.db, stmt).Scan(&watermark); err != nil {
		return domain.MaterialSnapshot{}, err
	}
	if input.Watermark != nil {
		if *input.Watermark > watermark {
			return domain.MaterialSnapshot{}, validator.Error{
				Message: "watermark has not been issued",
			}
		}
		watermark = *input.Watermark
	}
	after := input.AfterID
	if after == "" {
		after = uuid.Nil.String()
	}
	pageCTE := pg.CTE("page", pg.StringColumn("material_id")).AS(pg.SELECT(contentCatalogMaterials.MaterialID).
		FROM(contentCatalogMaterials).
		WHERE(contentCatalogMaterials.MaterialID.GT(uuidParam(after)).
			AND(contentCatalogMaterials.FirstVersion.LT_EQ(pg.Int64(watermark)))).
		ORDER_BY(contentCatalogMaterials.MaterialID.ASC()).FETCH_FIRST(pg.Int(int64(input.PageSize + 1))).ROWS_ONLY())
	proposalTable := pageCTE.ALIAS("p")
	vPage := pg.LATERAL(pg.SELECT(
		contentCatalogVersions.RevisionID.AS("revision_id"),
		contentCatalogVersions.Version.AS("version"),
		contentCatalogVersions.Tombstone.AS("tombstone"),
		contentCatalogVersions.Metadata.AS("metadata"),
		contentCatalogVersions.ActivityOccurredAt.AS("activity_occurred_at"),
	).
		FROM(contentCatalogVersions).
		WHERE(contentCatalogVersions.MaterialID.EQ(pg.StringColumn("material_id").From(proposalTable)).
			AND(contentCatalogVersions.Version.LT_EQ(pg.Int64(watermark)))).
		ORDER_BY(contentCatalogVersions.Version.DESC()).LIMIT(1)).AS("v")
	query := pg.WITH(pageCTE)(pg.SELECT(
		pg.StringColumn("material_id").From(proposalTable),
		pg.StringColumn("revision_id").From(vPage),
		pg.IntegerColumn("version").From(vPage),
		pg.BoolColumn("tombstone").From(vPage),
		pg.StringColumn("metadata").From(vPage),
		pg.TimestampzColumn("activity_occurred_at").From(vPage),
	).
		FROM(proposalTable.
			INNER_JOIN(vPage, sqlTrue)).
		ORDER_BY(pg.StringColumn("material_id").From(proposalTable).ASC()))
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return domain.MaterialSnapshot{}, err
	}
	var entries []domain.MaterialVersion
	if input.PageSize > 0 && input.PageSize <= domain.MaxMaterialSnapshotPage {
		entries = make([]domain.MaterialVersion, 0, input.PageSize+1)
	}
	entries, err = pgx.AppendRows(entries, rows, func(row pgx.CollectableRow) (domain.MaterialVersion, error) {
		var entry domain.MaterialVersion
		scanErr := row.Scan(&entry.MaterialID, &entry.RevisionID, &entry.Version, &entry.State.Tombstone, &entry.State.Metadata,
			&entry.ActivityOccurredAt)

		return entry, scanErr
	})
	if err != nil {
		return domain.MaterialSnapshot{}, err
	}
	page := domain.MaterialSnapshot{
		Watermark: watermark,
		Entries:   entries,
	}
	if len(entries) > int(input.PageSize) {
		page.Entries = entries[:input.PageSize]
		page.NextAfterID = page.Entries[len(page.Entries)-1].MaterialID
	}

	return page, nil
}

func (s *ContentItemStore) ConfirmMaterialRead(ctx context.Context, input domain.ConfirmMaterialReadInput) error {
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var revision string
		lock := pg.SELECT(contentItems.PublishedRevisionID).
			FROM(contentItems).
			WHERE(contentItems.ID.EQ(uuidParam(input.MaterialID)).
				AND(contentItems.Status.EQ(publishedState)).
				AND(pg.NOT(contentItems.ModerationHidden)).
				AND(contentItems.PublishedRevisionID.IS_NOT_NULL())).FOR(pg.SHARE())
		err := jetQueryRow(ctx, tx, lock).Scan(&revision)
		if errors.Is(err, pgx.ErrNoRows) {
			return service.ErrNotFound
		}
		if err != nil {
			return err
		}
		if input.RevisionID != revision {
			return service.ErrRevisionConflict
		}
		insert := contentReadConfirmations.INSERT(contentReadConfirmations.MaterialID, contentReadConfirmations.RevisionID, contentReadConfirmations.UserID).
			VALUES(uuidParam(input.MaterialID), uuidParam(input.RevisionID), uuidParam(input.ActorID)).
			ON_CONFLICT().DO_NOTHING()
		tag, err := jetExec(ctx, tx, insert)
		if err != nil || tag.RowsAffected() == 0 || s.activity.learning == "" {
			return err
		}
		var version int64
		latest := pg.SELECT(contentCatalogVersions.Version).
			FROM(contentCatalogVersions).
			WHERE(contentCatalogVersions.MaterialID.EQ(uuidParam(input.MaterialID))).
			ORDER_BY(contentCatalogVersions.Version.DESC()).LIMIT(1)
		if err = jetQueryRow(ctx, tx, latest).Scan(&version); err != nil {
			return err
		}
		event := newActivity(activity.MaterialReadConfirmed, input.MaterialID, input.RevisionID, version,
			activity.ReadConfirmation{
				UserID:   input.ActorID,
				Evidence: activity.SelfReported,
			})

		return s.enqueueActivity(ctx, tx, s.activity.learning, event.EventID, event.AggregateID, event)
	})
}
