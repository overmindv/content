package postgres

import (
	"context"
	"fmt"

	pg "github.com/go-jet/jet/v2/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/overmindv/content/internal/pkg/domain"
)

func (s *ContentItemStore) AvailableMaterialVersions(ctx context.Context, keys []domain.MaterialVersionKey) ([]domain.MaterialVersionKey, error) {
	materialIDs := make([]string, len(keys))
	revisionIDs := make([]string, len(keys))
	for i, key := range keys {
		materialIDs[i], revisionIDs[i] = key.MaterialID, key.RevisionID
	}
	// PostgreSQL разворачивает функции в SELECT параллельно по позициям массивов.
	wantedTable := pg.SELECT(
		pg.Func("unnest", uuidArray(materialIDs)).AS("material_id"),
		pg.Func("unnest", uuidArray(revisionIDs)).AS("revision_id"),
		pg.Func("generate_series", sqlOne, pg.Int64(int64(len(keys)))).AS("position"),
	).AsTable("wanted")
	itemTable := contentItems.AS("i")
	revisionTable := contentRevisions.AS("r")
	query := pg.SELECT(pg.CAST(itemTable.ID).AS_TEXT(), pg.CAST(revisionTable.ID).AS_TEXT()).
		FROM(wantedTable.
			INNER_JOIN(itemTable, itemTable.ID.EQ(pg.StringColumn("material_id").From(wantedTable)).
				AND(itemTable.PublishedRevisionID.EQ(pg.StringColumn("revision_id").From(wantedTable)))).
			INNER_JOIN(revisionTable, revisionTable.ID.EQ(itemTable.PublishedRevisionID).
				AND(revisionTable.ContentItemID.EQ(itemTable.ID)))).
		WHERE(itemTable.Status.EQ(publishedState).
			AND(pg.NOT(itemTable.ModerationHidden))).
		ORDER_BY(pg.IntegerColumn("position").From(wantedTable).ASC())
	rows, err := jetQuery(ctx, s.db, query)
	if err != nil {
		return nil, fmt.Errorf("query available material versions: %w", err)
	}
	available, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (domain.MaterialVersionKey, error) {
		var key domain.MaterialVersionKey
		scanErr := row.Scan(&key.MaterialID, &key.RevisionID)

		return key, scanErr
	})
	if err != nil {
		return nil, fmt.Errorf("scan available material versions: %w", err)
	}

	return available, nil
}
