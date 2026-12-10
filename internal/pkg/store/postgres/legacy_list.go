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

// Запас покрывает UUID, числа, timestamps и protobuf framing.
// Произвольные строки и элементы массивов учитываются отдельно.
const (
	legacyItemBytes  = 1024
	legacyTagBytes   = 128
	legacyAssetBytes = 256
	legacyArrayBytes = 32
)

func (s *ContentItemStore) List(ctx context.Context, actorID string) ([]domain.ContentItem, error) {
	remaining := int64(service.LegacyContentListMaxBytes)
	items := make([]domain.ContentItem, 0)
	_, err := s.readLegacyRows(ctx, legacyItemsQuery(actorID), &remaining, service.ErrLegacyContentListLimit, func(row scanner) error {
		item, err := scanContentItem(row)
		if err != nil {
			return err
		}
		item.Tags = make([]domain.Tag, 0)
		item.Assets = make([]domain.ContentAsset, 0)
		items = append(items, item)

		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return items, nil
	}
	indices := make(map[string]int, len(items))
	ids := make([]string, len(items))
	for i := range items {
		indices[items[i].ID] = i
		ids[i] = items[i].ID
	}
	_, err = s.readLegacyRows(ctx, legacyTagsQuery(ids, remaining), &remaining, service.ErrLegacyContentListLimit, func(row scanner) error {
		var tag domain.Tag
		var itemID string
		if scanErr := row.Scan(&tag.ID, &tag.Name, &tag.Slug, &tag.CreatedAt, &itemID); scanErr != nil {
			return scanErr
		}
		index, ok := indices[itemID]
		if !ok {
			return errors.New("unexpected legacy tag material")
		}
		items[index].Tags = append(items[index].Tags, tag)

		return nil
	})
	if err != nil {
		return nil, err
	}
	if query := legacyAssetsQuery(items, remaining); query != nil {
		_, err = s.readLegacyRows(ctx, query, &remaining, service.ErrLegacyContentListLimit, func(row scanner) error {
			asset, scanErr := scanContentAsset(row)
			if scanErr != nil {
				return scanErr
			}
			index, ok := indices[asset.ContentItemID]
			if !ok {
				return errors.New("unexpected legacy asset material")
			}
			items[index].Assets = append(items[index].Assets, asset)

			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	return items, nil
}

func legacyItemsQuery(actorID string) pg.Statement {
	data := pg.CTE("legacy_items",
		pg.StringColumn("id"), pg.StringColumn("type"), pg.StringColumn("status"),
		pg.StringColumn("title"), pg.StringColumn("slug"), pg.StringColumn("description"),
		pg.StringColumn("current_revision_id"), pg.StringColumn("published_revision_id"),
		pg.StringColumn("created_by"), pg.StringColumn("updated_by"),
		pg.TimestampzColumn("created_at"), pg.TimestampzColumn("updated_at"),
		pg.TimestampzColumn("published_at"), pg.TimestampzColumn("archived_at"),
		pg.IntegerColumn("estimated_minutes"), pg.StringArrayColumn("learning_outcomes"), pg.StringArrayColumn("topic_ids"),
		pg.StringColumn("revision_id"), pg.StringColumn("revision_content_item_id"), pg.IntegerColumn("revision"),
		pg.StringColumn("format"), pg.StringColumn("source"), pg.StringColumn("source_hash"), pg.StringColumn("message"),
		pg.StringColumn("revision_created_by"), pg.TimestampzColumn("revision_created_at"), pg.StringColumn("restored_from_revision_id"),
	).AS(visibleContentItems(actorID, sqlTrue,
		projectedTopicIDs(contentItems.ID, service.LegacyContentListMaxBytes/(36+legacyArrayBytes)+1)).
		ORDER_BY(contentItems.CreatedAt.DESC()).
		FETCH_FIRST(pg.Int(service.LegacyContentListMaxItems + 1)).ROWS_ONLY())
	bytes := legacyStringBytes(data, legacyItemBytes, "title", "slug", "description", "source", "source_hash", "message").
		ADD(legacyTextArrayBytes(pg.StringArrayColumn("learning_outcomes").From(data))).
		ADD(legacyTextArrayBytes(pg.StringArrayColumn("topic_ids").From(data)))

	return legacyBudgetQuery(data, bytes, service.LegacyContentListMaxItems, service.LegacyContentListMaxBytes, nil,
		pg.TimestampzColumn("created_at").From(data).DESC())
}

func legacyTagsQuery(ids []string, remaining int64) pg.Statement {
	maxRows := remaining / legacyTagBytes
	tag := contentTagsLookup
	link := contentTags
	data := pg.CTE("legacy_tags", pg.StringColumn("id"), pg.StringColumn("name"), pg.StringColumn("slug"),
		pg.TimestampzColumn("created_at"), pg.StringColumn("content_item_id")).AS(
		pg.SELECT(tag.ID, tag.Name, tag.Slug, tag.CreatedAt, link.ContentItemID).
			FROM(tag.INNER_JOIN(link, link.TagID.EQ(tag.ID))).
			WHERE(link.ContentItemID.EQ(pg.ANY(uuidArray(ids)))).
			ORDER_BY(link.ContentItemID.ASC(), tag.Name.ASC()).FETCH_FIRST(pg.Int(maxRows + 1)).ROWS_ONLY())

	return legacyBudgetQuery(data, legacyStringBytes(data, legacyTagBytes, "name", "slug"), maxRows, remaining, nil,
		pg.StringColumn("content_item_id").From(data).ASC(), pg.StringColumn("name").From(data).ASC())
}

func legacyAssetsQuery(items []domain.ContentItem, remaining int64) pg.Statement {
	ids := make([]string, 0, len(items))
	revisions := make([]string, 0, len(items))
	for _, item := range items {
		if item.CurrentRevisionID != "" {
			ids = append(ids, item.ID)
			revisions = append(revisions, item.CurrentRevisionID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// Массивы равной длины сохраняют пары material/revision при совместном unnest.
	selected := pg.SELECT(pg.Func("unnest", uuidArray(ids)).AS("item_id"),
		pg.Func("unnest", uuidArray(revisions)).AS("revision_id")).AsTable("selected_materials")
	page := pg.LATERAL(pg.SELECT(
		contentAssets.ID.AS("id"), contentAssets.ContentItemID.AS("content_item_id"), contentAssets.RevisionID.AS("revision_id"),
		contentAssets.AssetID.AS("asset_id"), contentAssets.Kind.AS("kind"), contentAssets.Title.AS("title"),
		contentAssets.Position.AS("position"), contentAssets.CreatedAt.AS("created_at"),
	).FROM(contentAssets).WHERE(contentAssets.ContentItemID.EQ(pg.StringColumn("item_id").From(selected)).
		AND(contentAssets.RevisionID.EQ(pg.StringColumn("revision_id").From(selected)))).
		ORDER_BY(contentAssets.Position.ASC(), contentAssets.ID.ASC()).
		FETCH_FIRST(pg.Int(validator.MaxAssets)).ROWS_ONLY()).AS("selected_assets")
	payload := page.AllColumns()
	data := pg.CTE("legacy_assets", pg.StringColumn("id"), pg.StringColumn("content_item_id"), pg.StringColumn("revision_id"),
		pg.StringColumn("asset_id"), pg.StringColumn("kind"), pg.StringColumn("title"), pg.IntegerColumn("position"), pg.TimestampzColumn("created_at")).
		AS(pg.SELECT(payload[0], payload[1:]...).FROM(selected.INNER_JOIN(page, sqlTrue)))

	return legacyBudgetQuery(data, legacyStringBytes(data, legacyAssetBytes, "title"), int64(len(items))*validator.MaxAssets, remaining, nil,
		pg.StringColumn("content_item_id").From(data).ASC(), pg.IntegerColumn("position").From(data).ASC(), pg.StringColumn("id").From(data).ASC())
}

func legacyStringBytes(data pg.SelectTable, base int64, names ...string) pg.IntegerExpression {
	bytes := pg.CAST(pg.Int(base)).AS_BIGINT()
	for _, name := range names {
		bytes = bytes.ADD(pg.IntExp(pg.COALESCE(pg.Func("octet_length", pg.StringColumn(name).From(data)), sqlZero)))
	}

	return bytes
}

func legacyTextArrayBytes(values pg.ColumnStringArray) pg.IntegerExpression {
	count := pg.IntExp(pg.COALESCE(pg.Func("cardinality", values), sqlZero))
	bytes := pg.IntExp(pg.CustomExpression(
		pg.Token("(SELECT COALESCE(SUM(octet_length(value)::bigint + 32), 0) FROM unnest("),
		values, pg.Token(") AS value)")))

	return pg.IntExp(pg.CASE().WHEN(count.GT(pg.Int(service.LegacyContentListMaxBytes / legacyArrayBytes))).
		THEN(pg.Int(service.LegacyContentListMaxBytes + 1)).ELSE(bytes))
}

func legacyBudgetQuery(data pg.CommonTableExpression, bytes pg.IntegerExpression, maxRows, maxBytes int64, filter pg.BoolExpression, order ...pg.OrderByClause) pg.Statement {
	total := pg.IntExp(pg.COALESCE(pg.SUMi(bytes), sqlZero))
	budget := pg.CTE("legacy_budget").AS(pg.SELECT(
		pg.COUNT(pg.StringColumn("id").From(data)).LT_EQ(pg.Int(maxRows)).AND(total.LT_EQ(pg.Int(maxBytes))).AS("allowed"),
		total.AS("bytes"),
	).FROM(data))
	allowed := pg.BoolColumn("allowed").From(budget)
	projections := append(pg.ProjectionList{allowed, pg.IntegerColumn("bytes").From(budget)}, data.AllColumns()...)

	// При отказе LEFT JOIN оставляет только контрольную строку, без payload.
	query := pg.SELECT(projections[0], projections[1:]...).FROM(budget.LEFT_JOIN(data, allowed)).ORDER_BY(order...)
	if filter != nil {
		query = query.WHERE(filter)
	}

	return pg.WITH(data, budget)(query)
}

func (s *ContentItemStore) readLegacyRows(ctx context.Context, query pg.Statement, remaining *int64, limit error, scan func(scanner) error) (bool, error) {
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var allowed bool
	var bytes int64
	found := false
	control := make([]any, len(rows.FieldDescriptions()))
	control[0], control[1] = &allowed, &bytes
	payload := legacyPayload{
		rows:   rows,
		prefix: make([]any, 2, len(control)),
	}
	for rows.Next() {
		// Budget CTE один для всего ответа; его поля достаточно декодировать в первой строке.
		if !found {
			found = true
			if err := rows.Scan(control...); err != nil {
				return false, err
			}
			if !allowed || bytes < 0 || bytes > *remaining {
				return false, limit
			}
		}
		if rows.RawValues()[2] == nil {
			continue
		}
		if err := scan(&payload); err != nil {
			return false, err
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	*remaining -= bytes

	return found, nil
}

type legacyPayload struct {
	rows   pgx.Rows
	prefix []any
}

func (r *legacyPayload) Scan(dest ...any) error {
	return r.rows.Scan(append(r.prefix, dest...)...)
}
