package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// supersededLock is the advisory lock key that keeps two processes (the export
// and the scheduler) from recomputing the flags at the same time.
const supersededLock = 0x73757065

// RecomputeSuperseded refreshes charger.superseded for cross-source dedup: a
// location-only register charger (bnetza/irve/antwerpen) is marked superseded
// when a richer source, one with ad-hoc prices and live status, covers the same
// spot (within 40 m, same normalised plug). A retired or private charger covers
// nothing: it is not shown itself. The public search and the bulk export leave
// superseded chargers out, so that e.g. a GP JOULE site published by both BNetzA
// and the Mobilithek appears once, as the priced version. Returns the number now
// superseded.
//
// Chargers are matched by grid cell first. A cell is 0.0005 degree of latitude
// (55 m) by 0.002 degree of longitude (over 40 m up to 79 degrees north), so
// everything within 40 m is in the same or an adjoining cell. Looking the
// neighbours up in the geo index instead takes minutes: dense cities have
// hundreds of chargers in each box. Many chargers share a spot, so distinct
// positions are matched rather than chargers.
//
// Only rows whose flag changes are written.
func (s *Store) RecomputeSuperseded(ctx context.Context) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, supersededLock); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
		WITH reg AS MATERIALIZED (
			SELECT c.id, c.geom::geometry AS g, upper(replace(COALESCE(c.plug_type,''),'_','')) AS plug
			FROM charger c
			WHERE c.cpo_id IN (SELECT id FROM cpo WHERE source_type IN (`+registerTypes+`))
		), spot AS MATERIALIZED (
			SELECT DISTINCT g, plug,
			       floor(ST_Y(g)/0.0005)::int AS cy, floor(ST_X(g)/0.002)::int AS cx
			FROM reg
		), rich AS MATERIALIZED (
			SELECT DISTINCT c.geom::geometry AS g, upper(replace(COALESCE(c.plug_type,''),'_','')) AS plug
			FROM charger c
			WHERE c.cpo_id IN (SELECT id FROM cpo WHERE source_type NOT IN (`+registerTypes+`))
			  AND NOT c.retired AND NOT c.private
		), near AS MATERIALIZED (
			SELECT g, plug, floor(ST_Y(g)/0.0005)::int + dy AS cy, floor(ST_X(g)/0.002)::int + dx AS cx
			FROM rich, generate_series(-1,1) dy, generate_series(-1,1) dx
		), hit AS MATERIALIZED (
			SELECT DISTINCT spot.g, spot.plug
			FROM spot JOIN near ON near.cy = spot.cy AND near.cx = spot.cx AND near.plug = spot.plug
			WHERE ST_DWithin(spot.g::geography, near.g::geography, 40)
		), dup AS MATERIALIZED (
			SELECT reg.id FROM reg JOIN hit ON hit.g = reg.g AND hit.plug = reg.plug
		), stale AS (
			UPDATE charger c SET superseded = false
			WHERE c.superseded AND NOT EXISTS (SELECT 1 FROM dup WHERE dup.id = c.id)
		), fresh AS (
			UPDATE charger c SET superseded = true
			FROM dup WHERE dup.id = c.id AND NOT c.superseded
		)
		SELECT count(*) FROM dup`).Scan(&n)
	})
	return n, err
}
