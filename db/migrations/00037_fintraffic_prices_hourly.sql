-- +goose Up
-- eParking (FI) publishes new tariffs throughout the day (211 on 2026-12-21),
-- so the daily price pass left chargers on tariffs newer than 04:00 unpriced
-- for up to a day. A Fintraffic price pass is three requests (~3 s).
UPDATE cpo SET poll_cron = '7 * * * *' WHERE id = 'fi-fintraffic';

-- +goose Down
UPDATE cpo SET poll_cron = '0 4 * * *' WHERE id = 'fi-fintraffic';
