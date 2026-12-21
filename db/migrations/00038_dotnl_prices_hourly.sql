-- +goose Up
-- About 60 DOT-NL tariffs change an hour (697 between 04:00 and 16:00 UTC on
-- 2026-12-21), so the daily price pass showed changed prices up to a day late.
-- A pass reads two files (~23 MB) and takes ~25 s.
UPDATE cpo SET poll_cron = '35 * * * *' WHERE id = 'dotnl';

-- +goose Down
UPDATE cpo SET poll_cron = '0 4 * * *' WHERE id = 'dotnl';
