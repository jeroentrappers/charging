-- +goose Up
-- E-Control availability now reads the register's DATEX II status publication:
-- one request a pass, so it can run every 10 minutes.
UPDATE cpo SET status_cron = '*/10 * * * *' WHERE id = 'at-econtrol';

-- +goose Down
UPDATE cpo SET status_cron = '*/20 * * * *' WHERE id = 'at-econtrol';
