package store

import (
	"context"
	"time"
)

// CountActiveChargers returns the number of non-retired chargers for a source.
// Used as a safety denominator before pruning (so a truncated feed can't wipe a
// source).
func (s *Store) CountActiveChargers(ctx context.Context, cpoID string) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx,
		`SELECT count(*) FROM charger WHERE cpo_id=$1 AND NOT retired`, cpoID).Scan(&n)
	return n, err
}

// RetireAbsentChargers reconciles a source's chargers against the full set seen
// in the latest pass: chargers not present are marked retired (dropped from the
// feeds and app, history kept), and any previously-retired charger that
// reappears is revived. seenEVSE[i]/seenConn[i] are the (evse_uid, connector_id)
// of one seen connector. Returns how many were newly retired / revived.
//
// The seen set is materialized in a CTE so the anti-/semi-joins are hash joins
// (not a per-row array scan), which stays fast at tens of thousands of rows.
func (s *Store) RetireAbsentChargers(ctx context.Context, cpoID string, seenEVSE, seenConn []string) (retired, revived int, err error) {
	return s.RetireAbsentChargersSince(ctx, cpoID, seenEVSE, seenConn, time.Time{})
}

// RetireAbsentChargersSince is RetireAbsentChargers that spares chargers seen
// at or after notSeenSince (zero: spare none), e.g. pushed after the listing
// it reconciles against was generated.
func (s *Store) RetireAbsentChargersSince(ctx context.Context, cpoID string, seenEVSE, seenConn []string, notSeenSince time.Time) (retired, revived int, err error) {
	var since *time.Time
	if !notSeenSince.IsZero() {
		since = &notSeenSince
	}
	// Retiring a charger also closes its open price: it is no longer published,
	// and an open version kept counting in the current-price stats and in every
	// later month of the price trend. A revived charger gets a new version on
	// its next pass.
	err = s.Pool.QueryRow(ctx, `
		WITH seen(evse_uid, connector_id) AS (
			SELECT DISTINCT * FROM unnest($2::text[], $3::text[])
		), gone AS (
			UPDATE charger c SET retired = true, retired_at = now()
			WHERE c.cpo_id = $1 AND NOT c.retired
			  AND ($4::timestamptz IS NULL OR c.last_seen_at < $4)
			  AND NOT EXISTS (
				SELECT 1 FROM seen s
				WHERE s.evse_uid = c.evse_uid AND s.connector_id = c.connector_id)
			RETURNING c.id
		), closed AS (
			UPDATE tariff_version t SET observed_to = now()
			FROM gone WHERE t.charger_id = gone.id AND t.observed_to IS NULL
		)
		SELECT count(*) FROM gone`,
		cpoID, seenEVSE, seenConn, since).Scan(&retired)
	if err != nil {
		return 0, 0, err
	}

	revived, err = s.ReviveChargers(ctx, cpoID, seenEVSE, seenConn)
	return retired, revived, err
}

// ReviveChargers un-retires the source's listed chargers (seenEVSE[i] /
// seenConn[i] per connector) and returns how many came back.
func (s *Store) ReviveChargers(ctx context.Context, cpoID string, seenEVSE, seenConn []string) (int, error) {
	tag, err := s.Pool.Exec(ctx, `
		WITH seen(evse_uid, connector_id) AS (
			SELECT DISTINCT * FROM unnest($2::text[], $3::text[])
		)
		UPDATE charger c SET retired = false, retired_at = NULL
		WHERE c.cpo_id = $1 AND c.retired
		  AND EXISTS (
			SELECT 1 FROM seen s
			WHERE s.evse_uid = c.evse_uid AND s.connector_id = c.connector_id)`,
		cpoID, seenEVSE, seenConn)
	if err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), nil
}
