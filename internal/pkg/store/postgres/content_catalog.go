package postgres

import (
	"context"
	"unicode"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
)

func writeLearningMetadata(ctx context.Context, tx pgx.Tx, id string, learning *domain.LearningMetadata) error {
	metadataCTE := pg.CTE("metadata").AS(contentItems.UPDATE(contentItems.EstimatedMinutes, contentItems.LearningOutcomes).
		SET(pg.CAST(valueParam(learning.EstimatedMinutes)).AS_INTEGER(), pg.COALESCE(textArray(learning.LearningOutcomes), pg.NewEnumValue("{}"))).
		WHERE(contentItems.ID.EQ(uuidParam(id))))
	_, err := jetExec(ctx, tx, replaceContentTopics(id, learning.TopicIDs, metadataCTE))

	return err
}

func replaceContentTopics(itemID string, topicIDs []string, ctes ...pg.CommonTableExpression) pg.Statement {
	topic := contentItemTopics
	topics := uuidArray(topicIDs)
	retained := pg.ArrayExp[pg.StringExpression](pg.COALESCE(topics, pg.NewEnumValue("{}")))
	removed := pg.CTE("removed").AS(topic.DELETE().
		WHERE(topic.ContentItemID.EQ(uuidParam(itemID)).
			AND(pg.NOT(topic.TopicID.EQ(pg.ANY(retained))))))
	insert := topic.INSERT(topic.ContentItemID, topic.TopicID).
		QUERY(pg.SELECT(uuidParam(itemID), pg.Func("unnest", topics))).
		ON_CONFLICT().DO_NOTHING()

	return pg.WITH(append(ctes, removed)...)(insert)
}

func (s *ContentItemStore) ListCatalog(ctx context.Context, filter domain.CatalogFilter, cursor *domain.CatalogCursor) ([]domain.CatalogEntry, error) {
	query, args := catalogQuery(filter, cursor)
	if filter.Search != "" {
		// Селективность подстроки сильно различается: общий prepared plan может
		// выбрать GIN для частого слова и прочитать весь индекс вместо первой страницы.
		args = append([]any{pgx.QueryExecModeExec}, args...)
	}
	rows, err := s.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.CatalogEntry, error) {
		var entry domain.CatalogEntry
		var author, revision *string
		err := row.Scan(&entry.ID, &entry.Type, &entry.Title, &entry.Slug, &entry.Status, &author, &entry.CreatedAt, &revision,
			&entry.Learning.EstimatedMinutes, &entry.Learning.LearningOutcomes, &entry.Learning.TopicIDs)
		entry.AuthorID, entry.RevisionID = stringFromPtr(author), stringFromPtr(revision)

		return entry, err
	})
}

func catalogQuery(filter domain.CatalogFilter, cursor *domain.CatalogCursor) (string, []any) {
	item := contentItems.AS("i")
	revision := contentRevisions
	// PK гарантирует одну строку: scalar lookup не строит hash всех ревизий
	// перед выдачей короткой страницы частого запроса.
	published := pg.StringExp(scalar(pg.SELECT(revision.ContentItemID).FROM(revision).
		WHERE(revision.ID.EQ(item.PublishedRevisionID)))).EQ(item.ID)
	visible := item.Status.NOT_EQ(publishedState).AND(item.CreatedBy.EQ(uuidParam(nullableString(filter.ActorID)))).
		OR(item.Status.EQ(publishedState).AND(pg.NOT(item.ModerationHidden)).AND(published))
	if filter.TopicID != "" {
		topic := contentItemTopics
		visible = visible.AND(pg.EXISTS(pg.SELECT(sqlOne).FROM(topic).
			WHERE(topic.ContentItemID.EQ(item.ID).AND(topic.TopicID.EQ(uuidParam(filter.TopicID))))))
	}
	if filter.AuthorID != "" {
		visible = visible.AND(item.CreatedBy.EQ(uuidParam(filter.AuthorID)))
	}
	if filter.Status != "" {
		visible = visible.AND(item.Status.EQ(pg.Text(string(filter.Status))))
	}
	if filter.Search != "" {
		if hasCatalogTrigram(filter.Search) {
			// Триграмма не совпадет с пустым заголовком. Этот предикат допускает GIN,
			// а короткий поиск сохраняет обычный план и статистику title.
			visible = visible.AND(item.Title.NOT_EQ(pg.NewEnumValue("")))
		}
		visible = visible.AND(pg.BoolExp(pg.CustomExpression(item.Title, pg.Token("ILIKE"), pg.Text("%"+filter.Search+"%"))))
	}
	if cursor != nil {
		visible = visible.AND(pg.ROW(item.CreatedAt, item.ID).
			LT(pg.ROW(pg.TimestampzT(cursor.CreatedAt), uuidParam(cursor.ID))))
	}

	return pg.SELECT(
		item.ID, item.Type, item.Title, item.Slug, item.Status, item.CreatedBy, item.CreatedAt,
		pg.CASE().WHEN(item.Status.EQ(publishedState)).THEN(item.PublishedRevisionID).ELSE(item.CurrentRevisionID),
		item.EstimatedMinutes, item.LearningOutcomes, catalogTopicIDs(item.ID),
	).FROM(item).WHERE(visible).
		ORDER_BY(item.CreatedAt.DESC(), item.ID.DESC()).
		FETCH_FIRST(pg.Int(int64(filter.PageSize + 1))).ROWS_ONLY().Sql()
}

func hasCatalogTrigram(search string) bool {
	consecutive := 0
	for _, char := range search {
		if !unicode.IsLetter(char) && !unicode.IsDigit(char) {
			consecutive = 0

			continue
		}
		consecutive++
		if consecutive == 3 {
			return true
		}
	}

	return false
}

func catalogTopicIDs(itemID pg.StringExpression) pg.Expression {
	return projectedTopicIDs(itemID, 0)
}

func projectedTopicIDs(itemID pg.StringExpression, maxCount int64) pg.Expression {
	topic := contentItemTopics
	query := pg.SELECT(pg.CAST(topic.TopicID).AS_TEXT()).FROM(topic).
		WHERE(topic.ContentItemID.EQ(itemID)).ORDER_BY(topic.TopicID.ASC())
	if maxCount > 0 {
		query = query.FETCH_FIRST(pg.Int(maxCount)).ROWS_ONLY()
	}

	return pg.CustomExpression(
		pg.Token("ARRAY("),
		query,
		pg.Token(")"),
	)
}
