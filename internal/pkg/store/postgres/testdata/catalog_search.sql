INSERT INTO content_items
    (id, type, status, title, slug, created_by, created_at, updated_at, moderation_hidden)
SELECT ('20000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       'article',
       CASE WHEN n % 7 < 2 THEN 'draft' WHEN n % 7 = 2 THEN 'archived' ELSE 'published' END,
       'Алгоритмы и структуры данных #' || n
           || CASE WHEN n % 9973 = 0 THEN ' квазикристалл' ELSE '' END
           || CASE WHEN n % 101 = 0 THEN ' ЛИНЕЙНАЯ АЛГЕБРА' ELSE '' END
           || CASE WHEN n % 73 = 0 THEN ' 100% a_b c\d' ELSE '' END,
       'catalog-search-' || n,
       ('00000000-0000-4000-8000-' || lpad((n % 50)::text, 12, '0'))::uuid,
       '2026-01-01'::timestamptz + (n / 2) * interval '1 second',
       '2026-01-01'::timestamptz,
       n % 13 = 0
FROM generate_series(1, 100000) AS n;
INSERT INTO content_items (id, type, status, title, slug, created_at)
SELECT ('40000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       'article', 'published', title, 'catalog-short-' || n, '2026-01-02'::timestamptz
FROM unnest(ARRAY['', 'а', 'ab', '_', '%', 'a_b', 'abc']) WITH ORDINALITY AS titles(title, n);

INSERT INTO content_revisions (id, content_item_id, revision, format, source, source_hash)
SELECT ('50000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       ('40000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       1, 'markdown', '# Short title', 'fixture'
FROM generate_series(1, 7) AS n;

INSERT INTO content_revisions (id, content_item_id, revision, format, source, source_hash)
SELECT ('30000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       ('20000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       1, 'markdown', '# Test material', 'fixture'
FROM generate_series(1, 100000) AS n;

UPDATE content_items AS i
SET current_revision_id = r.id,
    published_revision_id = CASE WHEN i.status = 'published' THEN r.id END
FROM content_revisions AS r WHERE r.content_item_id = i.id;

INSERT INTO content_item_topics (content_item_id, topic_id)
SELECT ('20000000-0000-4000-8000-' || lpad(n::text, 12, '0'))::uuid,
       ('10000000-0000-4000-8000-' || lpad((n % 20)::text, 12, '0'))::uuid
FROM generate_series(1, 100000) AS n;
