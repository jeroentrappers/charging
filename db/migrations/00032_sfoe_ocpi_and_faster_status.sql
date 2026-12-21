-- +goose Up
-- CH SFOE moved from the OICP files on data.geo.admin.ch (empty since
-- 2026-12-18) to its OCPI read API, which also carries prices and an
-- incremental status stream (internal/sfoe).
UPDATE cpo SET source_type = 'sfoe',
               ocpi_base_url = 'https://api.emobility-prod.prometheon.bfe.admin.ch/ocpi/',
               poll_cron = '0 */6 * * *',
               status_cron = '*/5 * * * *'
WHERE id = 'ch-sfoe';

-- DOT-NL (NDW) rewrites its file every minute and Eco-Movement generates its
-- publication on request; hourly status polls left both "unknown" most of the
-- hour. A status pass takes ~5 s (DOT-NL) and ~30 s (Eco-Movement).
UPDATE cpo SET status_cron = '*/5 * * * *' WHERE id IN ('dotnl', 'ecomovement');

-- +goose Down
UPDATE cpo SET source_type = 'oicp',
               ocpi_base_url = 'https://data.geo.admin.ch/ch.bfe.ladestellen-elektromobilitaet/data/ch.bfe.ladestellen-elektromobilitaet.json|https://data.geo.admin.ch/ch.bfe.ladestellen-elektromobilitaet/status/ch.bfe.ladestellen-elektromobilitaet.json',
               poll_cron = '0 5 * * *',
               status_cron = '*/15 * * * *'
WHERE id = 'ch-sfoe';
UPDATE cpo SET status_cron = '0 * * * *' WHERE id IN ('dotnl', 'ecomovement');
