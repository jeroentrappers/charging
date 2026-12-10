-- +goose Up
-- Data fixes that go with the code changes of 2026-12-10. The source registry is
-- seeded with ON CONFLICT DO NOTHING, so a changed URL or cadence in
-- source.Seeds() never reaches an existing database without this.

-- es-dgt moved to the NAP host; the old one has answered 502 since 2026-10-21.
UPDATE cpo SET ocpi_base_url = 'https://nap.dgt.es/datex2/v3/miterd/EnergyInfrastructureTablePublication/electrolineras.xml'
WHERE id = 'es-dgt' AND ocpi_base_url = 'https://infocar.dgt.es/datex2/v3/miterd/EnergyInfrastructureTablePublication/electrolineras.xml';

-- Location-only sources fetch the same file for both passes; at the same minute
-- the publisher rate-limits the second request (indigo: 429 on transportdata.be).
UPDATE cpo SET status_cron = '30 4 * * *' WHERE id = 'es-dgt' AND status_cron = '0 4 * * *';
UPDATE cpo SET status_cron = '30 5 * * *' WHERE id = 'indigo' AND status_cron = '0 5 * * *';

-- Passes cut off by a restart never recorded their end (fixed in recordRun), so
-- they looked like passes still running. Close them as aborted.
UPDATE ingest_run SET finished_at = started_at, error = 'aborted: process stopped before the pass finished'
WHERE finished_at IS NULL AND started_at < now() - interval '1 day';

-- Retire chargers stored before ingest checked locations (model.Connector.FixLocation):
-- placeholder positions near (0,0), and positions outside Europe that are neither
-- French overseas nor a swapped latitude/longitude (those are fixed on the next
-- pass instead). Full-snapshot sources would retire them on their next price pass
-- anyway; push sources (Mobilithek) never would.
UPDATE charger c SET retired = true, retired_at = now()
FROM cpo
WHERE cpo.id = c.cpo_id AND NOT c.retired AND (
      (abs(ST_Y(c.geom::geometry)) <= 1.5 AND abs(ST_X(c.geom::geometry)) <= 1.5)
   OR (    NOT (ST_Y(c.geom::geometry) BETWEEN 27 AND 72 AND ST_X(c.geom::geometry) BETWEEN -32 AND 45)
       AND NOT (ST_X(c.geom::geometry) BETWEEN 27 AND 72 AND ST_Y(c.geom::geometry) BETWEEN -32 AND 45)
       AND upper(coalesce(cpo.country, '')) <> 'FR'
       AND upper(c.evse_uid) NOT LIKE 'FR%'));

-- +goose Down
UPDATE cpo SET ocpi_base_url = 'https://infocar.dgt.es/datex2/v3/miterd/EnergyInfrastructureTablePublication/electrolineras.xml' WHERE id = 'es-dgt';
UPDATE cpo SET status_cron = '0 4 * * *' WHERE id = 'es-dgt';
UPDATE cpo SET status_cron = '0 5 * * *' WHERE id = 'indigo';
