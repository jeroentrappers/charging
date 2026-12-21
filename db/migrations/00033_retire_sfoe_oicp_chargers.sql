-- +goose Up
-- The SFOE OCPI API (00032) keys connectors by their real OCPI connector ids,
-- so the chargers from the retired OICP files (last seen 2026-12-18, when those
-- files went empty) don't match any new connector and stayed active beside
-- their successors. The normal retirement skips them: the new feed (~12.4k) is
-- less than half of the ~27.4k then held, which its truncation guard reads as
-- a broken feed. Retire them as a pass would, closing any open price.
WITH gone AS (
    UPDATE charger SET retired = true, retired_at = now()
    WHERE cpo_id = 'ch-sfoe' AND NOT retired
      AND last_seen_at < '2026-12-21 11:00:00+00'
    RETURNING id
)
UPDATE tariff_version t SET observed_to = now()
FROM gone WHERE t.charger_id = gone.id AND t.observed_to IS NULL;

-- +goose Down
SELECT 1;
