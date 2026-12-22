-- +goose NO TRANSACTION
-- +goose Up
-- Fetch errors quoted the feed URL, and EIPA's carries its token in the path.
-- The run log is shown on the public status page. New errors are stored without
-- the path; reduce the ones already there to scheme and host too.
UPDATE ingest_run
   SET error = regexp_replace(error, '(https?://)([^/[:space:]"@]*@)?([^/[:space:]"?]+)[^[:space:]"]*', '\1\3', 'g')
 WHERE error ~ 'https?://';

-- Free-text search in the chargers table. The expression must match
-- chargerSearchExpr in internal/store/store.go.
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE INDEX CONCURRENTLY IF NOT EXISTS charger_search_trgm_ix ON charger USING gin (
    lower(COALESCE(name,'') || E'\n' || COALESCE(address,'') || E'\n' || COALESCE(city,'') || E'\n' || COALESCE(postal_code,'') || E'\n' || COALESCE(evse_uid,'')) gin_trgm_ops)
 WHERE NOT retired;

-- Sort by price.
CREATE INDEX CONCURRENTLY IF NOT EXISTS tariff_price_ix ON tariff_version (comparable_price_eur, charger_id)
 WHERE observed_to IS NULL AND comparable_price_eur IS NOT NULL;

-- last_confirmed_at is by far the most frequent update of tariff_version, and
-- having it in an index ruled out heap-only updates: 99.9% of them wrote a new
-- entry into every index of the table. tariff_current_ux serves the same
-- lookups by charger.
DROP INDEX CONCURRENTLY IF EXISTS tariff_confirmed_ix;
-- Room on each page for those updates. Applies to pages written from now on.
ALTER TABLE tariff_version SET (fillfactor = 90);

-- Used 10 times since the statistics began.
DROP INDEX CONCURRENTLY IF EXISTS charger_postal_ix;

-- +goose Down
CREATE INDEX CONCURRENTLY IF NOT EXISTS charger_postal_ix ON charger (postal_code);
ALTER TABLE tariff_version RESET (fillfactor);
CREATE INDEX CONCURRENTLY IF NOT EXISTS tariff_confirmed_ix ON tariff_version (charger_id, last_confirmed_at DESC) WHERE observed_to IS NULL;
DROP INDEX CONCURRENTLY IF EXISTS tariff_price_ix;
DROP INDEX CONCURRENTLY IF EXISTS charger_search_trgm_ix;
