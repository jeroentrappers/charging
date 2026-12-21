-- +goose Up
-- France's consolidated dynamic IRVE file is rebuilt every couple of minutes,
-- not nightly, so a daily status pass left every French charger unknown. A
-- status pass downloads only that 10 MB file (the static base is cached).
UPDATE cpo SET status_cron = '*/10 * * * *' WHERE id = 'irve';

-- +goose Down
UPDATE cpo SET status_cron = '30 3 * * *' WHERE id = 'irve';
