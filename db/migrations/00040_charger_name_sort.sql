-- +goose NO TRANSACTION
-- +goose Up
-- Sort the chargers table by name without sorting a million names per page. The
-- expression and condition must match chargerListIDs in internal/store/store.go.
CREATE INDEX CONCURRENTLY IF NOT EXISTS charger_name_ix ON charger (lower(COALESCE(name,'')), id)
 WHERE NOT retired AND NOT private;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS charger_name_ix;
