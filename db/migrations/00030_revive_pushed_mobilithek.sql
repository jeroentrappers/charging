-- +goose Up
-- The first pulled-table retirement (2026-12-11) retired a few Mobilithek
-- chargers their publisher pushed again minutes later: pushes run ahead of the
-- static table. A pushed table now revives such chargers; revive the ones
-- already pushed since they were retired (their next price pass reprices them).
UPDATE charger c SET retired = false, retired_at = NULL
FROM cpo
WHERE cpo.id = c.cpo_id AND cpo.source_type = 'mobilithek'
  AND c.retired AND c.last_seen_at > c.retired_at;

-- +goose Down
SELECT 1;
