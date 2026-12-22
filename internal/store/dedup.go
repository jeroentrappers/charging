package store

import "context"

// RecomputeSuperseded refreshes charger.superseded for cross-source dedup: a
// blanket location-only register charger (bnetza/irve) is marked superseded
// when a richer priced source covers the same spot (within 40 m, same
// normalised plug). The bulk export filters these out, so the open dumps don't
// double-count chargers that several feeds cover. Returns the number now
// superseded. Driven from the (smaller) richer set for speed; run periodically
// (before each full export), not per-request.
//
// Only rows whose flag changes are written: clearing and setting it on all of
// them rewrote some 170k rows twice per export, and until the second statement
// finished every duplicate counted as unique.
func (s *Store) RecomputeSuperseded(ctx context.Context) (int64, error) {
	var n int64
	err := s.Pool.QueryRow(ctx, `
		WITH dup AS MATERIALIZED (
			SELECT DISTINCT reg.id
			FROM charger rich
			JOIN cpo rp ON rp.id = rich.cpo_id
			JOIN charger reg ON ST_DWithin(reg.geom, rich.geom, 40)
			WHERE rp.source_type NOT IN (`+registerTypes+`)
			  AND NOT rich.retired AND NOT rich.private
			  AND reg.cpo_id IN (SELECT id FROM cpo WHERE source_type IN (`+registerTypes+`))
			  AND reg.id <> rich.id
			  AND upper(replace(COALESCE(reg.plug_type,''),'_','')) = upper(replace(COALESCE(rich.plug_type,''),'_',''))
		), stale AS (
			UPDATE charger c SET superseded = false
			WHERE c.superseded AND NOT EXISTS (SELECT 1 FROM dup WHERE dup.id = c.id)
		), fresh AS (
			UPDATE charger c SET superseded = true
			FROM dup WHERE dup.id = c.id AND NOT c.superseded
		)
		SELECT count(*) FROM dup`).Scan(&n)
	return n, err
}
