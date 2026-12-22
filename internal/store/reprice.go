package store

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgconn"
)

// OpenTariff is a charger's open tariff version with its derived euro figures
// and what they are derived from.
type OpenTariff struct {
	VersionID   int64
	ChargerID   int64
	PowerKW     float64
	CurrentType string
	Components  []byte
	Comparable  *float64
	Prices      map[string]float64
}

// OpenTariffs returns up to limit open tariff versions of active chargers, in
// charger order, starting after the given charger id.
func (s *Store) OpenTariffs(ctx context.Context, after int64, limit int) ([]OpenTariff, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT tv.id, tv.charger_id, COALESCE(c.power_kw,0)::float8, COALESCE(c.current_type,''),
		       tv.price_components, tv.comparable_price_eur::float8, COALESCE(tv.comparable_prices,'{}'::jsonb)
		FROM tariff_version tv JOIN charger c ON c.id = tv.charger_id
		WHERE tv.observed_to IS NULL AND NOT c.retired AND tv.charger_id > $1
		ORDER BY tv.charger_id
		LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OpenTariff, 0, limit)
	for rows.Next() {
		var o OpenTariff
		var prices []byte
		if err := rows.Scan(&o.VersionID, &o.ChargerID, &o.PowerKW, &o.CurrentType, &o.Components, &o.Comparable, &prices); err != nil {
			return nil, err
		}
		o.Prices = decodePrices(prices)
		out = append(out, o)
	}
	return out, rows.Err()
}

// DerivedPrices is the euro figures to store on one tariff version.
type DerivedPrices struct {
	VersionID  int64
	Comparable *float64
	Prices     []byte
}

// UpdateDerivedPrices stores euro figures on tariff versions that are still open.
func (s *Store) UpdateDerivedPrices(ctx context.Context, ws []DerivedPrices) error {
	if len(ws) == 0 {
		return nil
	}
	ids := make([]int64, len(ws))
	comp := make([]*float64, len(ws))
	prices := make([]string, len(ws))
	for i, w := range ws {
		ids[i], comp[i], prices[i] = w.VersionID, w.Comparable, string(w.Prices)
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE tariff_version tv
		   SET comparable_price_eur = u.comparable, comparable_prices = u.prices::jsonb
		  FROM unnest($1::bigint[], $2::float8[], $3::text[]) AS u(id, comparable, prices)
		 WHERE tv.id = u.id AND tv.observed_to IS NULL`, ids, comp, prices)
	return err
}

// Unavailable reports whether err means the database could not be reached or
// could not do the work right now (restarting, out of connections or resources,
// deadlock), so that the same statement can succeed later. Errors about the
// data itself are not: repeating those fails the same way.
func Unavailable(err error) bool {
	if err == nil {
		return false
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if len(pg.Code) < 2 {
			return false
		}
		switch pg.Code[:2] {
		case "08", "40", "53", "55", "57", "58": // connection, rollback, resources, not ready, shutdown, system
			return true
		}
		return false
	}
	var conn *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &conn) || errors.As(err, &netErr) || pgconn.SafeToRetry(err) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
