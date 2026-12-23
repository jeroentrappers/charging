-- +goose Up
-- What the daily data check (Store.RecordAnomalies) currently finds wrong, one row
-- per charger and kind. A row goes away when the problem does. first_seen is NULL
-- for problems that were already there when the check first ran.
CREATE TABLE charger_anomaly (
    charger_id bigint NOT NULL REFERENCES charger(id) ON DELETE CASCADE,
    kind       text NOT NULL,
    first_seen timestamptz,
    last_seen  timestamptz NOT NULL,
    PRIMARY KEY (charger_id, kind)
);

-- +goose Down
DROP TABLE charger_anomaly;
