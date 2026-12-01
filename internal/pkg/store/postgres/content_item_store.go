package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/overmindv/content/internal/pkg/domain"
	"github.com/overmindv/content/internal/pkg/service"
	"github.com/overmindv/content/internal/pkg/validator"
)

// Имена событий контента, публикуемых в outbox (совместимы с прежним publisher).
const (
	eventContentItemCreated     = "content_item.created"
	eventContentItemUpdated     = "content_item.updated"
	eventContentItemDeleted     = "content_item.deleted"
	eventContentRevisionCreated = "content_revision.created"
)

// contentItemEvent — конверт события контент-айтема для outbox (совместим с прежним publisher).
type contentItemEvent struct {
	Event      string             `json:"event"`
	OccurredAt time.Time          `json:"occurred_at"`
	Item       domain.ContentItem `json:"item"`
}

// contentRevisionEvent — конверт события ревизии контента для outbox.
type contentRevisionEvent struct {
	Event      string                 `json:"event"`
	OccurredAt time.Time              `json:"occurred_at"`
	Revision   domain.ContentRevision `json:"revision"`
}

type ContentItemStore struct {
	db                *pgxpool.Pool
	outboxTopic       string
	outboxEnabled     bool
	manageAttachments bool
	scheduleReviews   bool
	editorialScores   bool
	activity          activityTopics
}

// StoreOption настраивает хранилище (например, атомарный outbox событий).
type StoreOption func(*ContentItemStore)

// WithOutbox включает постановку событий контента в transaction outbox (таблица outbox,
// DDL parker.OutboxSchema) в той же транзакции, что и бизнес-изменение: событие никогда
// не публикуется отдельно от коммита владеющей транзакции.
func WithOutbox(enabled bool, topic string) StoreOption {
	return func(s *ContentItemStore) {
		s.outboxEnabled = enabled
		s.outboxTopic = topic
	}
}

func NewContentItemStore(db *pgxpool.Pool, opts ...StoreOption) *ContentItemStore {
	store := &ContentItemStore{db: db}
	for _, opt := range opts {
		opt(store)
	}

	return store
}

type scanner interface {
	Scan(dest ...any) error
}

// execer — общий интерфейс Exec для pgx.Tx и пула (используется outbox-хелперами).
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func (s *ContentItemStore) PingContext(ctx context.Context) error {
	return s.db.Ping(ctx)
}

func (s *ContentItemStore) Create(ctx context.Context, input domain.CreateContentItemInput) (domain.ContentItem, error) {
	photos, err := draftPhotoIDs(input.Format, input.Source)
	if err != nil {
		return domain.ContentItem{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ContentItem{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	itemID := uuid.NewString()
	revisionID := uuid.NewString()

	insertItem := contentItems.INSERT(
		contentItems.ID,
		contentItems.Type,
		contentItems.Status,
		contentItems.Title,
		contentItems.Slug,
		contentItems.Description,
		contentItems.CreatedBy,
		contentItems.UpdatedBy,
	).
		VALUES(
			uuidParam(itemID),
			pg.Text(string(input.Type)),
			draftState,
			pg.Text(input.Title),
			pg.Text(input.Slug),
			pg.Text(input.Description),
			uuidParam(nullableString(input.CreatedBy)),
			uuidParam(nullableString(input.CreatedBy)),
		)
	_, err = jetExec(ctx, tx, insertItem)
	if err != nil {
		return domain.ContentItem{}, err
	}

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
			uuidParam(itemID),
			sqlOne,
			pg.Text(string(input.Format)),
			pg.Text(input.Source),
			pg.CAST(valueParam(hashSource(input.Source))).AS_TEXT(),
			pg.Text(input.Message),
			uuidParam(nullableString(input.CreatedBy)),
		)
	_, err = jetExec(ctx, tx, insertRevision)
	if err != nil {
		return domain.ContentItem{}, err
	}

	if err = s.attachTags(ctx, tx, itemID, input.Tags); err != nil {
		return domain.ContentItem{}, err
	}
	target := attachmentRevision{revisionID: revisionID}
	if err = s.saveRevisionAttachments(ctx, tx, itemID, input.CreatedBy,
		target, attachmentRevision{}, &domain.AttachmentSet{Assets: input.Assets}); err != nil {
		return domain.ContentItem{}, err
	}
	if err = requireRevisionPhotos(ctx, tx, itemID, target, photos); err != nil {
		return domain.ContentItem{}, err
	}
	if input.Learning != nil {
		if err = writeLearningMetadata(ctx, tx, itemID, input.Learning); err != nil {
			return domain.ContentItem{}, err
		}
	}

	updateCurrentRevision := contentItems.UPDATE(contentItems.CurrentRevisionID, contentItems.UpdatedAt).
		SET(uuidParam(revisionID), pg.NOW()).
		WHERE(contentItems.ID.EQ(uuidParam(itemID)))
	if _, err = jetExec(ctx, tx, updateCurrentRevision); err != nil {
		return domain.ContentItem{}, err
	}

	// Событие пишется в outbox атомарно с созданием контент-айтема.
	item, err := s.get(ctx, tx, itemID, input.CreatedBy)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if err = s.enqueueContentItem(ctx, tx, eventContentItemCreated, item); err != nil {
		return domain.ContentItem{}, err
	}

	if err = tx.Commit(ctx); err != nil {
		return domain.ContentItem{}, err
	}

	return item, nil
}

// enqueueContentItem пишет событие контент-айтема в outbox в текущей транзакции.
// Ошибка записи отменяет бизнес-изменение (атомарность publisher-гарантии).
func (s *ContentItemStore) enqueueContentItem(ctx context.Context, execer execer, eventName string, item domain.ContentItem) error {
	if !s.outboxEnabled || s.outboxTopic == "" {
		return nil
	}
	payload, err := json.Marshal(contentItemEvent{Event: eventName, OccurredAt: time.Now().UTC(), Item: item})
	if err != nil {
		return fmt.Errorf("marshal content item event: %w", err)
	}
	stmt := outbox.INSERT(outbox.Topic, outbox.MessageKey, outbox.MessageValue).
		VALUES(pg.Text(s.outboxTopic), pg.Text(item.ID), pg.Bytea(payload))
	if _, err = jetExec(ctx, execer, stmt); err != nil {
		return fmt.Errorf("insert content item event into outbox: %w", err)
	}

	return nil
}

// enqueueContentRevision пишет событие ревизии контента в outbox в текущей транзакции.
func (s *ContentItemStore) enqueueContentRevision(ctx context.Context, execer execer, revision domain.ContentRevision) error {
	if !s.outboxEnabled || s.outboxTopic == "" {
		return nil
	}
	payload, err := json.Marshal(contentRevisionEvent{Event: eventContentRevisionCreated, OccurredAt: time.Now().UTC(), Revision: revision})
	if err != nil {
		return fmt.Errorf("marshal content revision event: %w", err)
	}
	stmt := outbox.INSERT(outbox.Topic, outbox.MessageKey, outbox.MessageValue).
		VALUES(pg.Text(s.outboxTopic), pg.Text(revision.ContentItemID), pg.Bytea(payload))
	if _, err = jetExec(ctx, execer, stmt); err != nil {
		return fmt.Errorf("insert content revision event into outbox: %w", err)
	}

	return nil
}

func (s *ContentItemStore) Get(ctx context.Context, id, actorID string) (domain.ContentItem, error) {
	return s.get(ctx, s.db, id, actorID)
}

func visibleContentItems(actorID string, condition pg.BoolExpression) pg.SelectStatement {
	itemTable := contentItems
	revisionTable := contentRevisions.AS("r")
	actorIsOwner := itemTable.CreatedBy.EQ(uuidParam(nullableString(actorID)))

	return pg.SELECT(
		itemTable.ID,
		itemTable.Type,
		itemTable.Status,
		itemTable.Title,
		itemTable.Slug,
		itemTable.Description,
		revisionTable.ID,
		itemTable.PublishedRevisionID,
		itemTable.CreatedBy,
		pg.CASE().WHEN(actorIsOwner).THEN(itemTable.UpdatedBy).ELSE(revisionTable.CreatedBy),
		itemTable.CreatedAt,
		pg.CASE().WHEN(actorIsOwner).THEN(itemTable.UpdatedAt).ELSE(pg.COALESCE(pg.GREATEST(itemTable.PublishedAt, revisionTable.CreatedAt), itemTable.CreatedAt)),
		itemTable.PublishedAt,
		itemTable.ArchivedAt,
		itemTable.EstimatedMinutes,
		itemTable.LearningOutcomes,
		catalogTopicIDs(itemTable.ID),
		revisionTable.ID,
		revisionTable.ContentItemID,
		revisionTable.Revision,
		revisionTable.Format,
		revisionTable.Source,
		revisionTable.SourceHash,
		revisionTable.Message,
		revisionTable.CreatedBy,
		revisionTable.CreatedAt,
		revisionTable.RestoredFromRevisionID,
	).
		FROM(itemTable.
			LEFT_JOIN(revisionTable, revisionTable.ContentItemID.EQ(itemTable.ID).
				AND(revisionTable.ID.EQ(pg.StringExp(pg.CASE().WHEN(actorIsOwner).THEN(itemTable.CurrentRevisionID).ELSE(itemTable.PublishedRevisionID)))))).
		WHERE(actorIsOwner.
			OR(itemTable.Status.EQ(publishedState).
				AND(pg.NOT(itemTable.ModerationHidden)).
				AND(revisionTable.ID.IS_NOT_NULL())).AND(condition))
}

func (s *ContentItemStore) List(ctx context.Context, actorID string) ([]domain.ContentItem, error) {
	stmt := visibleContentItems(actorID, sqlTrue).ORDER_BY(contentItems.CreatedAt.DESC())
	rows, err := jetQuery(ctx, s.db, stmt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]domain.ContentItem, 0)
	for rows.Next() {
		item, scanErr := scanContentItem(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	for i := range items {
		if err = s.loadItemRelations(ctx, s.db, &items[i]); err != nil {
			return nil, err
		}
	}

	return items, nil
}

func (s *ContentItemStore) Update(ctx context.Context, input domain.UpdateContentItemInput) (domain.ContentItem, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ContentItem{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	query := contentItems.UPDATE(
		contentItems.Type,
		contentItems.Title,
		contentItems.Slug,
		contentItems.Description,
		contentItems.UpdatedBy,
		contentItems.UpdatedAt,
	).
		SET(
			pg.Text(string(input.Type)),
			pg.Text(input.Title),
			pg.Text(input.Slug),
			pg.Text(input.Description),
			uuidParam(nullableString(input.UpdatedBy)),
			pg.NOW(),
		).
		WHERE(contentItems.ID.EQ(uuidParam(input.ID)).
			AND(contentItems.CreatedBy.EQ(uuidParam(nullableString(input.UpdatedBy)))).
			AND(contentItems.Status.EQ(draftState)))
	tag, err := jetExec(ctx, tx, query)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if tag.RowsAffected() == 0 {
		if _, err = lockOwnedContentItem(ctx, tx, input.ID, input.UpdatedBy); err != nil {
			return domain.ContentItem{}, err
		}

		return domain.ContentItem{}, service.ErrInvalidState
	}
	if err = s.invalidateInitialPublication(ctx, tx, input.ID, input.UpdatedBy); err != nil {
		return domain.ContentItem{}, err
	}
	if input.Learning != nil {
		if err = writeLearningMetadata(ctx, tx, input.ID, input.Learning); err != nil {
			return domain.ContentItem{}, err
		}
	}

	// Событие пишется в outbox атомарно с обновлением айтема.
	item, err := s.get(ctx, tx, input.ID, input.UpdatedBy)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if err = s.enqueueContentItem(ctx, tx, eventContentItemUpdated, item); err != nil {
		return domain.ContentItem{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.ContentItem{}, err
	}

	return item, nil
}

func (s *ContentItemStore) ChangeState(ctx context.Context, input domain.ChangeContentItemStateInput, target domain.ContentStatus) (domain.ContentItem, error) {
	if target != domain.ContentStatusPublished && target != domain.ContentStatusArchived {
		return domain.ContentItem{}, service.ErrInvalidState
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ContentItem{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	current, err := lockOwnedContentItem(ctx, tx, input.ID, input.ActorID)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if current.hidden || (current.status == domain.ContentStatusArchived && target != current.status) {
		return domain.ContentItem{}, service.ErrInvalidState
	}
	if err = current.checkRevision(input.ExpectedRevisionID); err != nil {
		return domain.ContentItem{}, err
	}
	if target == domain.ContentStatusPublished {
		if current.status == domain.ContentStatusDraft {
			var reviewing bool
			stmt := pg.SELECT(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(contentChangeProposals).
				WHERE(contentChangeProposals.ContentItemID.EQ(uuidParam(input.ID)).
					AND(contentChangeProposals.AuthorID.EQ(uuidParam(input.ActorID))).
					AND(contentChangeProposals.Status.EQ(openProposalState)).
					AND(contentChangeProposals.InitialPublication))))
			if err = jetQueryRow(ctx, tx, stmt).Scan(&reviewing); err != nil {
				return domain.ContentItem{}, err
			}
			if reviewing {
				return domain.ContentItem{}, service.ErrReviewRequired
			}
		}
		if err = validatePublication(ctx, tx, input.ID, current.revisionID); err != nil {
			return domain.ContentItem{}, err
		}
	}
	if target == current.status && (target == domain.ContentStatusArchived || current.publishedRevisionID == current.revisionID) {
		return s.get(ctx, tx, input.ID, input.ActorID)
	}
	if target == domain.ContentStatusPublished {
		if err = s.requireAttachmentBindings(ctx, tx, input.ID, current.revisionID); err != nil {
			return domain.ContentItem{}, err
		}
	}

	query := contentItems.UPDATE(
		contentItems.Status,
		contentItems.PublishedRevisionID,
		contentItems.PublishedAt,
		contentItems.ArchivedAt,
		contentItems.UpdatedBy,
		contentItems.UpdatedAt,
	).
		SET(
			pg.Text(string(target)),
			pg.CASE().WHEN(pg.Text(string(target)).EQ(publishedState)).THEN(contentItems.CurrentRevisionID).ELSE(contentItems.PublishedRevisionID),
			pg.CASE().WHEN(pg.Text(string(target)).EQ(publishedState)).THEN(pg.NOW()).ELSE(contentItems.PublishedAt),
			pg.CASE().WHEN(pg.Text(string(target)).EQ(archivedState)).THEN(pg.NOW()).ELSE(pg.NULL),
			uuidParam(input.ActorID),
			pg.NOW(),
		).
		WHERE(contentItems.ID.EQ(uuidParam(input.ID)))
	if _, err = jetExec(ctx, tx, query); err != nil {
		return domain.ContentItem{}, err
	}
	item, err := s.get(ctx, tx, input.ID, input.ActorID)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if err = s.enqueueContentItem(ctx, tx, eventContentItemUpdated, item); err != nil {
		return domain.ContentItem{}, err
	}
	if item.PublishedRevisionID != "" {
		if _, err = s.recordMaterialState(ctx, tx, item, target == domain.ContentStatusArchived); err != nil {
			return domain.ContentItem{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.ContentItem{}, err
	}

	return item, nil
}

func validatePublication(ctx context.Context, tx pgx.Tx, itemID, revisionID string) error {
	var format domain.ContentFormat
	var source *string
	var tooManyAssets bool
	revisionTable := contentRevisions.AS("r")
	query := pg.SELECT(
		revisionTable.Format,
		pg.CASE().WHEN(revisionTable.Format.EQ(pg.NewEnumValue("markdown")).
			AND(pg.OCTET_LENGTH(revisionTable.Source).LT_EQ(pg.CAST(valueParam(validator.MaxSourceBytes)).AS_INTEGER()))).THEN(revisionTable.Source),
		pg.EXISTS(pg.SELECT(sqlOne).
			FROM(contentAssets).
			WHERE(contentAssets.ContentItemID.EQ(uuidParam(itemID)).
				AND(contentAssets.RevisionID.EQ(uuidParam(revisionID)))).OFFSET(int64(validator.MaxAssets))),
	).
		FROM(revisionTable).
		WHERE(revisionTable.ContentItemID.EQ(uuidParam(itemID)).
			AND(revisionTable.ID.EQ(uuidParam(revisionID))))
	err := jetQueryRow(ctx, tx, query).
		Scan(&format, &source, &tooManyAssets)
	if errors.Is(err, pgx.ErrNoRows) {
		return service.ErrInvalidState
	}
	if err != nil {
		return err
	}
	if format == domain.ContentFormatMarkdown && source == nil {
		return validator.ValidateSourceSize(validator.MaxSourceBytes + 1)
	}
	if tooManyAssets {
		return validator.ValidateAssetCount(validator.MaxAssets + 1)
	}

	photos, err := validator.PublishablePhotoIDs(format, stringFromPtr(source))
	if err != nil {
		return err
	}

	return requireRevisionPhotos(ctx, tx, itemID, attachmentRevision{revisionID: revisionID}, photos)
}

func (s *ContentItemStore) Delete(ctx context.Context, id, actorID string) (domain.ContentItem, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ContentItem{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()
	if _, err = lockOwnedContentItem(ctx, tx, id, actorID); err != nil {
		return domain.ContentItem{}, err
	}
	item, err := s.get(ctx, tx, id, actorID)
	if err != nil {
		return domain.ContentItem{}, err
	}

	query := contentItems.DELETE().
		WHERE(contentItems.ID.EQ(uuidParam(id)))
	tag, err := jetExec(ctx, tx, query)
	if err != nil {
		return domain.ContentItem{}, err
	}
	if tag.RowsAffected() != 1 {
		return domain.ContentItem{}, service.ErrNotFound
	}
	if err = s.retireAttachmentBindings(ctx, tx, id, false); err != nil {
		return domain.ContentItem{}, err
	}

	// Событие пишется в outbox атомарно с удалением айтема.
	if err = s.enqueueContentItem(ctx, tx, eventContentItemDeleted, item); err != nil {
		return domain.ContentItem{}, err
	}
	if item.Status == domain.ContentStatusPublished && item.PublishedRevisionID != "" {
		if _, err = s.recordMaterialState(ctx, tx, item, true); err != nil {
			return domain.ContentItem{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.ContentItem{}, err
	}

	return item, nil
}

func (s *ContentItemStore) CreateRevision(ctx context.Context, input domain.CreateContentRevisionInput) (domain.ContentRevision, error) {
	photos, err := draftPhotoIDs(input.Format, input.Source)
	if err != nil {
		return domain.ContentRevision{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return domain.ContentRevision{}, err
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	itemID := input.ContentItemID
	current, err := lockOwnedContentItem(ctx, tx, itemID, input.CreatedBy)
	if err != nil {
		return domain.ContentRevision{}, err
	}
	if current.status == domain.ContentStatusArchived ||
		(input.DraftMetadata != nil && current.status != domain.ContentStatusDraft) {
		return domain.ContentRevision{}, service.ErrInvalidState
	}
	if err = current.checkRevision(input.ExpectedRevisionID); err != nil {
		return domain.ContentRevision{}, err
	}

	var revisionNumber int
	nextRevision := pg.SELECT(pg.IntExp(pg.COALESCE(pg.MAXi(contentRevisions.Revision), sqlZero)).ADD(sqlOne)).
		FROM(contentRevisions).
		WHERE(contentRevisions.ContentItemID.EQ(uuidParam(itemID)))
	if err = jetQueryRow(ctx, tx, nextRevision).Scan(&revisionNumber); err != nil {
		return domain.ContentRevision{}, err
	}

	revisionID := uuid.NewString()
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
			uuidParam(itemID),
			pg.CAST(valueParam(revisionNumber)).AS_INTEGER(),
			pg.Text(string(input.Format)),
			pg.Text(input.Source),
			pg.CAST(valueParam(hashSource(input.Source))).AS_TEXT(),
			pg.Text(input.Message),
			uuidParam(nullableString(input.CreatedBy)),
		).
		RETURNING(
			contentRevisions.ID,
			contentRevisions.ContentItemID,
			contentRevisions.Revision,
			contentRevisions.Format,
			contentRevisions.Source,
			contentRevisions.SourceHash,
			contentRevisions.Message,
			contentRevisions.CreatedBy,
			contentRevisions.CreatedAt,
			contentRevisions.RestoredFromRevisionID,
		)
	revision, err := scanContentRevision(jetQueryRow(ctx, tx, insertRevision))
	if err != nil {
		return domain.ContentRevision{}, err
	}

	target := attachmentRevision{revisionID: revision.ID}
	if err = s.saveRevisionAttachments(ctx, tx, itemID, input.CreatedBy,
		target, attachmentRevision{revisionID: current.revisionID}, input.Attachments); err != nil {
		return domain.ContentRevision{}, err
	}
	if err = requireRevisionPhotos(ctx, tx, itemID, target, photos); err != nil {
		return domain.ContentRevision{}, err
	}
	var title *string
	if draft := input.DraftMetadata; draft != nil {
		title = &draft.Title
		stmt := replaceContentTopics(itemID, draft.TopicIDs)
		if _, err = jetExec(ctx, tx, stmt); err != nil {
			return domain.ContentRevision{}, err
		}
	}
	updateItem := contentItems.UPDATE(contentItems.CurrentRevisionID, contentItems.UpdatedBy, contentItems.Title, contentItems.UpdatedAt).
		SET(
			uuidParam(revision.ID),
			uuidParam(nullableString(input.CreatedBy)),
			pg.COALESCE(pg.CAST(valueParam(title)).AS_TEXT(), contentItems.Title),
			pg.NOW(),
		).
		WHERE(contentItems.ID.EQ(uuidParam(itemID)))
	if current.status == domain.ContentStatusDraft {
		savedCTE := pg.CTE("saved", pg.StringColumn("id")).AS(contentItems.UPDATE(contentItems.CurrentRevisionID, contentItems.UpdatedBy, contentItems.Title, contentItems.UpdatedAt).
			SET(
				uuidParam(revision.ID),
				uuidParam(nullableString(input.CreatedBy)),
				pg.COALESCE(pg.CAST(valueParam(title)).AS_TEXT(), contentItems.Title),
				pg.NOW(),
			).
			WHERE(contentItems.ID.EQ(uuidParam(itemID))).
			RETURNING(contentItems.ID))
		saveAndClose := pg.WITH(savedCTE)(contentChangeProposals.UPDATE(contentChangeProposals.Status, contentChangeProposals.ClosedAt).
			SET(closedProposalState, statementTime).
			WHERE(contentChangeProposals.ContentItemID.EQ(uuidParam(itemID)).
				AND(contentChangeProposals.AuthorID.EQ(uuidParam(nullableString(input.CreatedBy)))).
				AND(contentChangeProposals.Status.EQ(openProposalState)).
				AND(contentChangeProposals.InitialPublication).
				AND(pg.EXISTS(pg.SELECT(sqlOne).
					FROM(savedCTE)))).
			RETURNING(contentChangeProposals.ID, contentChangeProposals.HeadRevisionID))
		row := jetQueryRow(ctx, tx, saveAndClose)
		if err = s.retireInvalidatedProposal(ctx, tx, row); err != nil {
			return domain.ContentRevision{}, err
		}
	} else if _, err = jetExec(ctx, tx, updateItem); err != nil {
		return domain.ContentRevision{}, err
	}

	// Событие пишется в outbox атомарно с созданием ревизии.
	if err = s.enqueueContentRevision(ctx, tx, revision); err != nil {
		return domain.ContentRevision{}, err
	}
	if title != nil && s.outboxEnabled && s.outboxTopic != "" {
		item, readErr := s.get(ctx, tx, itemID, input.CreatedBy)
		if readErr != nil {
			return domain.ContentRevision{}, readErr
		}
		if err = s.enqueueContentItem(ctx, tx, eventContentItemUpdated, item); err != nil {
			return domain.ContentRevision{}, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return domain.ContentRevision{}, err
	}

	return revision, nil
}

func (s *ContentItemStore) ListRevisions(ctx context.Context, contentItemID, actorID string) ([]domain.ContentRevision, error) {
	query := pg.SELECT(
		contentRevisions.ID,
		contentRevisions.ContentItemID,
		contentRevisions.Revision,
		contentRevisions.Format,
		contentRevisions.Source,
		contentRevisions.SourceHash,
		contentRevisions.Message,
		contentRevisions.CreatedBy,
		contentRevisions.CreatedAt,
		contentRevisions.RestoredFromRevisionID,
	).
		FROM(contentRevisions).
		WHERE(contentRevisions.ContentItemID.EQ(uuidParam(contentItemID)).
			AND(pg.EXISTS(pg.SELECT(sqlOne).
				FROM(contentItems).
				WHERE(contentItems.ID.EQ(uuidParam(contentItemID)).
					AND(contentItems.CreatedBy.EQ(uuidParam(nullableString(actorID)))))))).
		ORDER_BY(contentRevisions.Revision.DESC())
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	revisions := make([]domain.ContentRevision, 0)
	for rows.Next() {
		revision, scanErr := scanContentRevision(rows)
		if scanErr != nil {
			return nil, scanErr
		}

		revisions = append(revisions, revision)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(revisions) > 0 {
		return revisions, nil
	}

	var exists bool
	existsQuery := pg.SELECT(pg.EXISTS(pg.SELECT(sqlOne).
		FROM(contentItems).
		WHERE(contentItems.ID.EQ(uuidParam(contentItemID)).
			AND(contentItems.CreatedBy.EQ(uuidParam(nullableString(actorID)))))))
	if err = jetQueryRow(ctx, s.db, existsQuery).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, service.ErrNotFound
	}

	return revisions, nil
}

type lockedContentItem struct {
	status              domain.ContentStatus
	revisionID          string
	publishedRevisionID string
	hidden              bool
}

func (item lockedContentItem) checkRevision(expected string) error {
	if item.revisionID == "" || item.revisionID != expected {
		return service.ErrRevisionConflict
	}

	return nil
}

func lockOwnedContentItem(ctx context.Context, tx pgx.Tx, id, actorID string) (lockedContentItem, error) {
	var item lockedContentItem
	var current, published *string
	query := pg.SELECT(contentItems.Status, contentItems.CurrentRevisionID, contentItems.PublishedRevisionID, contentItems.ModerationHidden).
		FROM(contentItems).
		WHERE(contentItems.ID.EQ(uuidParam(id)).
			AND(contentItems.CreatedBy.EQ(uuidParam(nullableString(actorID))))).FOR(pg.UPDATE())
	err := jetQueryRow(ctx, tx, query).Scan(&item.status, &current, &published, &item.hidden)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockedContentItem{}, service.ErrNotFound
	}
	if err != nil {
		return lockedContentItem{}, err
	}
	item.revisionID = stringFromPtr(current)
	item.publishedRevisionID = stringFromPtr(published)

	return item, nil
}

func (s *ContentItemStore) get(ctx context.Context, queryer queryer, id, actorID string) (domain.ContentItem, error) {
	query := visibleContentItems(actorID, contentItems.ID.EQ(uuidParam(id)))
	item, err := scanContentItem(jetQueryRow(ctx, queryer, query))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ContentItem{}, service.ErrNotFound
	}
	if err != nil {
		return domain.ContentItem{}, err
	}
	if err = s.loadItemRelations(ctx, queryer, &item); err != nil {
		return domain.ContentItem{}, err
	}

	return item, nil
}

func (s *ContentItemStore) attachTags(ctx context.Context, tx pgx.Tx, contentItemID string, tags []string) error {
	for _, tag := range tags {
		slug := tagSlug(tag)
		tagID := uuid.NewString()
		upsertTag := contentTagsLookup.INSERT(contentTagsLookup.ID, contentTagsLookup.Name, contentTagsLookup.Slug).
			VALUES(uuidParam(tagID), pg.Text(tag), pg.Text(slug)).
			ON_CONFLICT(contentTagsLookup.Slug).DO_UPDATE(pg.SET(contentTagsLookup.Name.SET(contentTagsLookup.EXCLUDED.Name))).
			RETURNING(contentTagsLookup.ID)
		if err := jetQueryRow(ctx, tx, upsertTag).Scan(&tagID); err != nil {
			return err
		}
		attachTag := contentTags.INSERT(contentTags.ContentItemID, contentTags.TagID).
			VALUES(uuidParam(contentItemID), uuidParam(tagID)).
			ON_CONFLICT(contentTags.ContentItemID, contentTags.TagID).DO_NOTHING()
		if _, err := jetExec(ctx, tx, attachTag); err != nil {
			return err
		}
	}

	return nil
}

func (s *ContentItemStore) loadItemRelations(ctx context.Context, queryer queryer, item *domain.ContentItem) error {
	tags, err := s.listTags(ctx, queryer, item.ID)
	if err != nil {
		return err
	}
	assets, err := s.listAssets(ctx, queryer, item.ID, item.CurrentRevisionID)
	if err != nil {
		return err
	}

	item.Tags = tags
	item.Assets = assets

	return nil
}

func (s *ContentItemStore) listTags(ctx context.Context, queryer queryer, contentItemID string) ([]domain.Tag, error) {
	tagTable := contentTagsLookup.AS("t")
	tagLinkTable := contentTags.AS("ct")
	query := pg.SELECT(tagTable.ID, tagTable.Name, tagTable.Slug, tagTable.CreatedAt).
		FROM(tagTable.
			INNER_JOIN(tagLinkTable, tagLinkTable.TagID.EQ(tagTable.ID))).
		WHERE(tagLinkTable.ContentItemID.EQ(uuidParam(contentItemID))).
		ORDER_BY(tagTable.Name.ASC())
	rows, err := jetQuery(ctx, queryer, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	tags := make([]domain.Tag, 0)
	for rows.Next() {
		var tag domain.Tag
		if err := rows.Scan(&tag.ID, &tag.Name, &tag.Slug, &tag.CreatedAt); err != nil {
			return nil, err
		}

		tags = append(tags, tag)
	}

	return tags, rows.Err()
}

func (s *ContentItemStore) listAssets(ctx context.Context, queryer queryer, contentItemID, revisionID string) ([]domain.ContentAsset, error) {
	query := pg.SELECT(
		contentAssets.ID,
		contentAssets.ContentItemID,
		contentAssets.RevisionID,
		contentAssets.AssetID,
		contentAssets.Kind,
		contentAssets.Title,
		contentAssets.Position,
		contentAssets.CreatedAt,
	).
		FROM(contentAssets).
		WHERE(contentAssets.ContentItemID.EQ(uuidParam(contentItemID)).
			AND(contentAssets.RevisionID.EQ(uuidParam(nullableString(revisionID))))).
		ORDER_BY(contentAssets.Position.ASC(), contentAssets.ID.ASC()).FETCH_FIRST(pg.Int(int64(validator.MaxAssets))).ROWS_ONLY()
	rows, err := jetQuery(ctx, queryer, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	assets := make([]domain.ContentAsset, 0)
	for rows.Next() {
		asset, err := scanContentAsset(rows)
		if err != nil {
			return nil, err
		}

		assets = append(assets, asset)
	}

	return assets, rows.Err()
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func scanContentItem(row scanner) (domain.ContentItem, error) {
	var item domain.ContentItem
	var contentType string
	var status string
	var currentRevisionID *string
	var publishedRevisionID *string
	var createdBy *string
	var updatedBy *string
	var publishedAt *time.Time
	var archivedAt *time.Time
	var revision domain.ContentRevision
	var revisionID *string
	var revisionContentItemID *string
	var revisionNumber *int64
	var revisionFormat *string
	var revisionSource *string
	var revisionSourceHash *string
	var revisionMessage *string
	var revisionCreatedBy *string
	var revisionCreatedAt *time.Time
	var restoredFrom *string
	var learning domain.LearningMetadata

	err := row.Scan(
		&item.ID,
		&contentType,
		&status,
		&item.Title,
		&item.Slug,
		&item.Description,
		&currentRevisionID,
		&publishedRevisionID,
		&createdBy,
		&updatedBy,
		&item.CreatedAt,
		&item.UpdatedAt,
		&publishedAt,
		&archivedAt,
		&learning.EstimatedMinutes,
		&learning.LearningOutcomes,
		&learning.TopicIDs,
		&revisionID,
		&revisionContentItemID,
		&revisionNumber,
		&revisionFormat,
		&revisionSource,
		&revisionSourceHash,
		&revisionMessage,
		&revisionCreatedBy,
		&revisionCreatedAt,
		&restoredFrom,
	)
	if err != nil {
		return domain.ContentItem{}, err
	}

	item.Type = domain.ContentType(contentType)
	item.Status = domain.ContentStatus(status)
	item.CurrentRevisionID = stringFromPtr(currentRevisionID)
	item.PublishedRevisionID = stringFromPtr(publishedRevisionID)
	item.CreatedBy = stringFromPtr(createdBy)
	item.UpdatedBy = stringFromPtr(updatedBy)
	item.PublishedAt = publishedAt
	item.ArchivedAt = archivedAt
	if learning.EstimatedMinutes != 0 || len(learning.TopicIDs) != 0 || len(learning.LearningOutcomes) != 0 {
		item.Learning = &learning
	}

	if revisionID != nil {
		revision.ID = *revisionID
		revision.ContentItemID = *revisionContentItemID
		if revisionNumber != nil {
			revision.Revision = int(*revisionNumber)
		}
		revision.Format = domain.ContentFormat(stringFromPtr(revisionFormat))
		revision.Source = stringFromPtr(revisionSource)
		revision.SourceHash = stringFromPtr(revisionSourceHash)
		revision.Message = stringFromPtr(revisionMessage)
		revision.CreatedBy = stringFromPtr(revisionCreatedBy)
		revision.RestoredFromRevisionID = stringFromPtr(restoredFrom)
		if revisionCreatedAt != nil {
			revision.CreatedAt = *revisionCreatedAt
		}
		item.CurrentRevision = &revision
	}

	return item, nil
}

func scanContentRevision(row scanner) (domain.ContentRevision, error) {
	var revision domain.ContentRevision
	var format string
	var createdBy *string
	var restoredFrom *string

	err := row.Scan(
		&revision.ID,
		&revision.ContentItemID,
		&revision.Revision,
		&format,
		&revision.Source,
		&revision.SourceHash,
		&revision.Message,
		&createdBy,
		&revision.CreatedAt,
		&restoredFrom,
	)
	if err != nil {
		return domain.ContentRevision{}, err
	}

	revision.Format = domain.ContentFormat(format)
	revision.CreatedBy = stringFromPtr(createdBy)
	revision.RestoredFromRevisionID = stringFromPtr(restoredFrom)

	return revision, nil
}

func scanContentAsset(row scanner) (domain.ContentAsset, error) {
	var asset domain.ContentAsset
	var revisionID *string
	var kind string

	err := row.Scan(
		&asset.ID,
		&asset.ContentItemID,
		&revisionID,
		&asset.AssetID,
		&kind,
		&asset.Title,
		&asset.Position,
		&asset.CreatedAt,
	)
	if err != nil {
		return domain.ContentAsset{}, err
	}

	asset.RevisionID = stringFromPtr(revisionID)
	asset.Kind = domain.AssetKind(kind)

	return asset, nil
}

func hashSource(source string) string {
	sum := sha256.Sum256([]byte(source))

	return hex.EncodeToString(sum[:])
}

func nullableString(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	return value
}

func stringFromPtr(value *string) string {
	if value == nil {
		return ""
	}

	return *value
}

func tagSlug(tag string) string {
	return strings.Join(strings.Fields(strings.ToLower(tag)), "-")
}
