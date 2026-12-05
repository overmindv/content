-- +goose NO TRANSACTION
-- +goose Up
CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;

CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_content_items_title_trgm
    ON content_items USING gin (title public.gin_trgm_ops)
    WHERE title <> '';

-- +goose StatementBegin
DO $$
BEGIN
    -- После отмены CONCURRENTLY имя может остаться, но индекс непригоден для поиска.
    IF NOT EXISTS (
        SELECT 1
        FROM pg_index AS i
        JOIN pg_class AS c ON c.oid = i.indexrelid
        JOIN pg_am AS am ON am.oid = c.relam
        JOIN pg_attribute AS a ON a.attrelid = i.indrelid AND a.attname = 'title'
        JOIN pg_opclass AS op ON op.oid = i.indclass[0]
        WHERE i.indexrelid = to_regclass(format('%I.idx_content_items_title_trgm', current_schema()))
          AND i.indrelid = 'content_items'::regclass
          AND i.indisvalid AND i.indisready AND i.indislive
          AND NOT i.indisunique AND NOT i.indisexclusion
          AND i.indnkeyatts = 1 AND i.indnatts = 1
          AND i.indkey[0] = a.attnum AND i.indcollation[0] = a.attcollation
          AND i.indexprs IS NULL
          AND pg_get_expr(i.indpred, i.indrelid) = '(title <> ''''::text)'
          AND am.amname = 'gin' AND op.opcname = 'gin_trgm_ops'
          AND op.opcnamespace = 'public'::regnamespace
    ) THEN
        RAISE EXCEPTION 'idx_content_items_title_trgm is invalid or has an unexpected definition; inspect it before retrying the migration';
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS idx_content_items_title_trgm;
