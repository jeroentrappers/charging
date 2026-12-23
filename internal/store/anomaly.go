package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// anomalyQuery lists (charger_id, kind) for everything the daily check looks for.
// The first group comes from pricing.Check. The others can be genuine; they are
// listed so that a new cluster of them gets noticed.
const anomalyQuery = `
	WITH cur AS (
		SELECT c.id, c.power_kw, c.current_type, c.plug_type, c.geom, c.city,
		       tv.price_components->>'issue' AS issue, tv.comparable_price_eur AS price
		FROM charger c LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL
		WHERE NOT c.retired AND NOT c.private
	)
	SELECT id, issue AS kind FROM cur WHERE issue IS NOT NULL
	UNION ALL
	-- Slow chargers pass 100 euro on time fees alone in a full session.
	SELECT id, 'session_over_100' FROM cur WHERE price > 100 AND power_kw > 4
	UNION ALL
	SELECT id, 'free' FROM cur WHERE price = 0
	UNION ALL
	SELECT id, 'wrong_power_or_type' FROM cur
	WHERE current_type = 'AC' AND (power_kw >= 50 OR plug_type ILIKE '%COMBO%' OR plug_type ILIKE '%CHADEMO%')
	UNION ALL
	SELECT unnest(array_agg(id)), 'shared_position' FROM cur
	WHERE city <> '' GROUP BY geom HAVING count(DISTINCT lower(trim(city))) >= 3
	UNION ALL
	SELECT cur.id, 'price_flapping' FROM cur
	JOIN (SELECT charger_id FROM tariff_version WHERE observed_from > now() - interval '7 days'
	      GROUP BY charger_id HAVING count(*) >= 20) f ON f.charger_id = cur.id`

// RecordAnomalies checks all active public chargers and brings charger_anomaly up
// to date. It returns how many problems there are and how many are new.
func (s *Store) RecordAnomalies(ctx context.Context) (total, added int64, err error) {
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var first bool
		if err := tx.QueryRow(ctx, `SELECT NOT EXISTS (SELECT 1 FROM charger_anomaly)`).Scan(&first); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			WITH up AS (
				INSERT INTO charger_anomaly (charger_id, kind, first_seen, last_seen)
				SELECT id, kind, CASE WHEN $1 THEN NULL ELSE now() END, now()
				FROM (`+anomalyQuery+`) q
				ON CONFLICT (charger_id, kind) DO UPDATE SET last_seen = excluded.last_seen
				RETURNING first_seen)
			SELECT count(*), count(*) FILTER (WHERE first_seen = now()) FROM up`, first).Scan(&total, &added); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM charger_anomaly WHERE last_seen < now()`)
		return err
	})
	return total, added, err
}

// AnomalyKind is the number of chargers with one kind of problem.
type AnomalyKind struct {
	Kind  string `json:"kind"`
	Total int    `json:"total"`
	New   int    `json:"new"` // first seen in the last 7 days
}

// AnomalyGroup is one kind of problem at one operator within a source.
type AnomalyGroup struct {
	AnomalyKind
	CPOID     string     `json:"cpo_id"`
	Operator  string     `json:"operator"`
	Example   string     `json:"example"`
	FirstSeen *time.Time `json:"first_seen"` // latest; null when all predate the check
}

// AnomalyReport is the outcome of the latest daily check.
type AnomalyReport struct {
	CheckedAt *time.Time     `json:"checked_at"`
	Kinds     []AnomalyKind  `json:"kinds"`
	Groups    []AnomalyGroup `json:"groups"` // new ones first, then by size; at most 300
}

// Anomalies reports what the latest check found.
func (s *Store) Anomalies(ctx context.Context) (AnomalyReport, error) {
	r := AnomalyReport{Kinds: []AnomalyKind{}, Groups: []AnomalyGroup{}}
	if err := s.Pool.QueryRow(ctx, `SELECT max(last_seen) FROM charger_anomaly`).Scan(&r.CheckedAt); err != nil {
		return r, err
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT kind, count(*), count(*) FILTER (WHERE first_seen > now() - interval '7 days')
		FROM charger_anomaly GROUP BY kind ORDER BY 3 DESC, 2 DESC`)
	if err != nil {
		return r, err
	}
	kinds, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (k AnomalyKind, err error) {
		err = row.Scan(&k.Kind, &k.Total, &k.New)
		return k, err
	})
	if err != nil {
		return r, err
	}
	rows, err = s.Pool.Query(ctx, `
		SELECT a.kind, c.cpo_id, split_part(COALESCE(c.name,''), ' · ', 1) AS operator,
		       count(*), count(*) FILTER (WHERE a.first_seen > now() - interval '7 days') AS fresh,
		       COALESCE(min(c.name),''), max(a.first_seen)
		FROM charger_anomaly a JOIN charger c ON c.id = a.charger_id
		GROUP BY 1, 2, 3 ORDER BY fresh DESC, 4 DESC, 1, 2, 3 LIMIT 300`)
	if err != nil {
		return r, err
	}
	groups, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (g AnomalyGroup, err error) {
		err = row.Scan(&g.Kind, &g.CPOID, &g.Operator, &g.Total, &g.New, &g.Example, &g.FirstSeen)
		return g, err
	})
	if err != nil {
		return r, err
	}
	r.Kinds, r.Groups = append(r.Kinds, kinds...), append(r.Groups, groups...)
	return r, nil
}
