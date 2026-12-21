-- +goose Up
-- E-Control availability now tiles the /search endpoint (~1,100 requests a
-- pass instead of ~15,800 for the register walk), so it can run every 20
-- minutes instead of twice a day.
UPDATE cpo SET status_cron = '*/20 * * * *' WHERE id = 'at-econtrol';

-- +goose Down
UPDATE cpo SET status_cron = '0 */12 * * *' WHERE id = 'at-econtrol';
