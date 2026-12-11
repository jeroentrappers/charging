-- +goose Up
-- Status pushes still reached chargers retired for impossible coordinates in
-- 00027 (mob-ufc) and reopened their prices after 00028 closed them; the push
-- lookups now skip retired chargers. Close what reopened in between.
UPDATE tariff_version t
SET observed_to = greatest(coalesce(c.retired_at, now()), t.observed_from)
FROM charger c
WHERE c.id = t.charger_id AND c.retired AND t.observed_to IS NULL;

-- +goose Down
SELECT 1;
