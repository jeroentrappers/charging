-- +goose Up
-- mob-delnd is Smartlab's ladenetz.de Mobilithek offer: it stopped pushing on
-- 2026-10-01 and was discontinued on 2026-10-19 in favour of e-clearing.net
-- AFIR (ingested as mob-echs, which covers ~70% of the same sites). A push feed
-- is never pruned by a pass, so retire its chargers here; the statement below
-- then closes any price they held.
UPDATE charger SET retired = true, retired_at = now()
WHERE cpo_id = 'mob-delnd' AND NOT retired;

-- A retired charger no longer publishes a price, but its version stayed open:
-- ~39k of them counted in the current-price stats and in every month of the
-- price trend since. Close each at the moment the charger was retired (never
-- before the version opened). RetireAbsentChargers now does this as it retires.
UPDATE tariff_version t
SET observed_to = greatest(coalesce(c.retired_at, now()), t.observed_from)
FROM charger c
WHERE c.id = t.charger_id AND c.retired AND t.observed_to IS NULL;

-- One version closed 0.6 ms before it opened (clock skew between two writers
-- in 2026-06); give it a zero-length range so range checks hold.
UPDATE tariff_version SET observed_to = observed_from WHERE observed_to < observed_from;

-- The monthly price rollup counted those chargers; let it rebuild.
DELETE FROM tariff_price_month;

-- +goose Down
-- Closing is not reversed: the open versions were wrong.
SELECT 1;
