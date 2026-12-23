// Package store is the persistence layer. It uses pgx directly (rather than a
// query generator) because the schema leans on PostGIS geography and numeric
// types, which are cleaner to handle with explicit geo expressions and casts.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/report"
)

type Store struct{ Pool *pgxpool.Pool }

func New(ctx context.Context, dsn string) (*Store, error) {
	return NewWithCredentials(ctx, dsn, "")
}

// NewWithCredentials is New with the user and password taken from credFile on
// every new connection instead of from the DSN, so a rotation lands without a
// restart (see credentials.go). An empty credFile keeps the DSN's own
// credentials, which is what local runs and the one-shot migrator want.
func NewWithCredentials(ctx context.Context, dsn, credFile string, opts ...Option) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	for _, o := range opts {
		o(cfg)
	}
	if credFile != "" {
		creds, err := newCredentials(credFile)
		if err != nil {
			return nil, err
		}
		cfg.BeforeConnect = func(_ context.Context, cc *pgx.ConnConfig) error {
			creds.apply(cc)
			return nil
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{Pool: pool}, nil
}

// Option adjusts the pool configuration before the pool is created.
type Option func(*pgxpool.Config)

// WithRuntimeParam sets a Postgres session parameter on every connection.
func WithRuntimeParam(name, value string) Option {
	return func(c *pgxpool.Config) { c.ConnConfig.RuntimeParams[name] = value }
}

func (s *Store) Close() { s.Pool.Close() }

// freshSQL is the SQL test for "this charger's availability is current", with
// the staleness window in seconds as the given parameter (e.g. "$8"). Needs the
// charger_status row as st and the cpo row as p. A status is current when
// staleness is disabled (window <= 0), or it is a real reading (not empty or
// UNKNOWN, which carry no availability) and either
//   - the charger's own status row was written within the window,
//   - its source pushed within the window (delta push feeds only send changes), or
//   - its source's last successful status poll still vouches for it
//     (status_fresh_until; polls also write only what changed).
func freshSQL(param string) string {
	// COALESCE: a source with no push or poll heartbeat yields NULL, not false.
	return fmt.Sprintf(`(%[1]s <= 0 OR COALESCE(st.updated_at IS NOT NULL AND st.status NOT IN ('', 'UNKNOWN') AND (
		st.updated_at > now() - make_interval(secs => %[1]s)
		OR p.last_push_at > now() - make_interval(secs => %[1]s)
		OR p.status_fresh_until > now()), false))`, param)
}

// LiveState is the availability of one charger as the UI shows it: the same
// fields (and the same freshness rule) as the charger endpoints.
type LiveState struct {
	ID             int64      `json:"id"`
	AvailableCount int        `json:"available_count"`
	UpdatedAt      *time.Time `json:"status_updated_at"`
	Stale          bool       `json:"availability_stale"`
}

// LiveStates reads the current availability of the given chargers (missing or
// retired ids are left out), for the live-update hub.
func (s *Store) LiveStates(ctx context.Context, ids []int64, staleAfter time.Duration) ([]LiveState, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.Pool.Query(ctx, fmt.Sprintf(`
		SELECT c.id, COALESCE(st.available_count,0), st.updated_at, (NOT %s)
		FROM charger c
		LEFT JOIN charger_status st ON st.charger_id = c.id
		LEFT JOIN cpo p ON p.id = c.cpo_id
		WHERE c.id = ANY($1) AND NOT c.retired`, freshSQL("$2")), ids, staleAfter.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]LiveState, 0, len(ids))
	for rows.Next() {
		var l LiveState
		if err := rows.Scan(&l.ID, &l.AvailableCount, &l.UpdatedAt, &l.Stale); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// MarkStatusFresh records a successful status poll: the source's statuses count
// as current until the given time (see freshSQL).
func (s *Store) MarkStatusFresh(ctx context.Context, cpoID string, until time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE cpo SET status_fresh_until=$2 WHERE id=$1`, cpoID, until)
	return err
}

// ---- CPO registry ----

type CPO struct {
	ID          string
	Name        string
	OCPIBaseURL string
	OCPIVersion string
	TokenEnv    string
	Token       string // DB-stored token (secret); preferred over TokenEnv. Never serialized.
	PollCron    string // price (tariff) poll schedule
	StatusCron  string // availability poll schedule
	SourceType  string // "ocpi" (default) | "datex"
	Enabled     bool
	Country     string // ISO 3166-1 alpha-2 country of this CPO's chargers (e.g. "BE")
}

const cpoCols = `id, name, ocpi_base_url, ocpi_version, COALESCE(token_env,''), COALESCE(token,''), poll_cron, status_cron, source_type, enabled, country`

func scanCPO(row interface{ Scan(...any) error }) (CPO, error) {
	var c CPO
	err := row.Scan(&c.ID, &c.Name, &c.OCPIBaseURL, &c.OCPIVersion, &c.TokenEnv, &c.Token, &c.PollCron, &c.StatusCron, &c.SourceType, &c.Enabled, &c.Country)
	return c, err
}

// SeedCPO inserts a source only if it does not already exist, so restarts never
// clobber operator-managed fields (enabled, token, schedules).
func (s *Store) SeedCPO(ctx context.Context, c CPO) error {
	c.defaults()
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO cpo (id, name, ocpi_base_url, ocpi_version, token_env, poll_cron, status_cron, source_type, enabled, country)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (id) DO NOTHING`,
		c.ID, c.Name, c.OCPIBaseURL, c.OCPIVersion, c.TokenEnv, c.PollCron, c.StatusCron, c.SourceType, c.Enabled, c.Country)
	return err
}

// BumpCPOPush records that we just heard from a source via push, so the
// read-path freshness check can keep its (delta-fed) chargers live between
// per-charger status updates. A no-op if the cpo row doesn't exist.
func (s *Store) BumpCPOPush(ctx context.Context, cpoID string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE cpo SET last_push_at=now() WHERE id=$1`, cpoID)
	return err
}

// MobPullTarget is one Mobilithek source to reconcile by pulling its static
// publication (locations + ad-hoc price) over the M2M pull API.
type MobPullTarget struct {
	CPOID    string
	StaticID string // Mobilithek subscription id of the static ("table") publication
}

// MobilithekPullTargets returns the Mobilithek sources configured for static
// reconcile (those with a pull_static_id set), busiest-id-first is irrelevant so
// it's ordered by id for stable staggering.
func (s *Store) MobilithekPullTargets(ctx context.Context) ([]MobPullTarget, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id, pull_static_id FROM cpo
		WHERE source_type='mobilithek' AND COALESCE(pull_static_id,'') <> ''
		ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MobPullTarget
	for rows.Next() {
		var t MobPullTarget
		if err := rows.Scan(&t.CPOID, &t.StaticID); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpsertCPO fully creates or replaces a source (admin "add/replace"). It does
// not touch the token (use SetToken) so callers can't accidentally wipe it.
func (s *Store) UpsertCPO(ctx context.Context, c CPO) error {
	c.defaults()
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO cpo (id, name, ocpi_base_url, ocpi_version, token_env, poll_cron, status_cron, source_type, enabled, country)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		ON CONFLICT (id) DO UPDATE SET
			name=EXCLUDED.name, ocpi_base_url=EXCLUDED.ocpi_base_url,
			ocpi_version=EXCLUDED.ocpi_version, token_env=EXCLUDED.token_env,
			poll_cron=EXCLUDED.poll_cron, status_cron=EXCLUDED.status_cron,
			source_type=EXCLUDED.source_type, enabled=EXCLUDED.enabled,
			country=EXCLUDED.country`,
		c.ID, c.Name, c.OCPIBaseURL, c.OCPIVersion, c.TokenEnv, c.PollCron, c.StatusCron, c.SourceType, c.Enabled, c.Country)
	return err
}

func (c *CPO) defaults() {
	if c.StatusCron == "" {
		c.StatusCron = "*/3 * * * *"
	}
	if c.PollCron == "" {
		c.PollCron = "0 4 * * *"
	}
	if c.SourceType == "" {
		c.SourceType = "ocpi"
	}
	// Country is ISO 3166-1 alpha-2, stored uppercase. Sources derived from a
	// DATEX publicationCreator arrive lowercase (e.g. "de"); normalize so a
	// country maps to exactly one export region bucket.
	c.Country = strings.ToUpper(strings.TrimSpace(c.Country))
}

func (s *Store) ListEnabledCPOs(ctx context.Context) ([]CPO, error) {
	return s.listCPOs(ctx, "WHERE enabled")
}

func (s *Store) ListAllCPOs(ctx context.Context) ([]CPO, error) {
	return s.listCPOs(ctx, "")
}

func (s *Store) listCPOs(ctx context.Context, where string) ([]CPO, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+cpoCols+` FROM cpo `+where+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CPO
	for rows.Next() {
		c, err := scanCPO(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) GetCPO(ctx context.Context, id string) (CPO, bool, error) {
	c, err := scanCPO(s.Pool.QueryRow(ctx, `SELECT `+cpoCols+` FROM cpo WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return CPO{}, false, nil
	}
	return c, err == nil, err
}

func (s *Store) SetEnabled(ctx context.Context, id string, enabled bool) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE cpo SET enabled=$2 WHERE id=$1`, id, enabled)
	return tag.RowsAffected() > 0, err
}

func (s *Store) SetToken(ctx context.Context, id, token string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE cpo SET token=NULLIF($2,'') WHERE id=$1`, id, token)
	return tag.RowsAffected() > 0, err
}

func (s *Store) DeleteCPO(ctx context.Context, id string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM cpo WHERE id=$1`, id)
	return tag.RowsAffected() > 0, err
}

// ---- Chargers + status ----

// UpsertCharger inserts or updates a connector by its stable identity and
// returns its internal id. Geography is built from lon/lat in SQL.
func (s *Store) UpsertCharger(ctx context.Context, c model.Connector) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `
		INSERT INTO charger
			(cpo_id, evse_uid, connector_id, geom, power_kw, plug_type, current_type, name, address, postal_code, city, private, last_seen_at)
		VALUES
			($1,$2,$3, ST_SetSRID(ST_MakePoint($4,$5),4326)::geography, $6,$7,$8,$9,$10,$11,$12,$13, now())
		ON CONFLICT (cpo_id, evse_uid, connector_id) DO UPDATE SET
			geom=EXCLUDED.geom, power_kw=EXCLUDED.power_kw, plug_type=EXCLUDED.plug_type,
			current_type=EXCLUDED.current_type, name=EXCLUDED.name, address=EXCLUDED.address,
			postal_code=EXCLUDED.postal_code, city=EXCLUDED.city, private=EXCLUDED.private, last_seen_at=now()
		RETURNING id`,
		c.CPOID, c.EVSEUID, c.ConnectorID, c.Lon, c.Lat,
		c.PowerKW, model.NormalizePlug(c.PlugType), c.CurrentType, c.Name, c.Address, c.PostalCode, c.City, model.IsPrivateName(c.Name)).Scan(&id)
	return id, err
}

// ConnectorKey identifies a connector within one source.
type ConnectorKey struct{ EVSEUID, ConnectorID string }

// ConnectorStatuses returns the stored status of every active connector of one
// source, keyed by (evse_uid, connector_id).
func (s *Store) ConnectorStatuses(ctx context.Context, cpoID string) (map[ConnectorKey]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT c.evse_uid, c.connector_id, st.status
		FROM charger c JOIN charger_status st ON st.charger_id = c.id
		WHERE c.cpo_id = $1 AND NOT c.retired`, cpoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[ConnectorKey]string{}
	for rows.Next() {
		var k ConnectorKey
		var status string
		if err := rows.Scan(&k.EVSEUID, &k.ConnectorID, &status); err != nil {
			return nil, err
		}
		out[k] = status
	}
	return out, rows.Err()
}

// EVSEConnector is a charger row needed to apply a status/price update keyed by
// (cpo, evse) — i.e. all connectors of one refill point.
type EVSEConnector struct {
	ID          int64
	ConnectorID string
	PowerKW     float64
	CurrentType string
}

// ChargersForEVSE returns the connectors of one EVSE/refill-point, so a pushed
// status (which references the refill point, not individual connectors) can be
// applied to all of them. Retired chargers are left out: a push that still
// mentions one must not give it a status or reopen its price.
func (s *Store) ChargersForEVSE(ctx context.Context, cpoID, evseUID string) ([]EVSEConnector, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT id, COALESCE(connector_id,''), COALESCE(power_kw,0)::float8, COALESCE(current_type,'')
		 FROM charger WHERE cpo_id=$1 AND evse_uid=$2 AND NOT retired`, cpoID, evseUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EVSEConnector
	for rows.Next() {
		var e EVSEConnector
		if err := rows.Scan(&e.ID, &e.ConnectorID, &e.PowerKW, &e.CurrentType); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ChargersForEVSEAny is ChargersForEVSE without the CPO filter: it matches by the
// (globally-unique eMI3) EVSE id alone. Used by overlay feeds whose status/price
// pushes don't carry — or don't agree on — the CPO that originally seeded the
// charger (e.g. eliso pushes a flat per-EVSE feed, but the locations were seeded
// under a broker/aggregator CPO).
func (s *Store) ChargersForEVSEAny(ctx context.Context, evseUID string) ([]EVSEConnector, error) {
	rows, err := s.Pool.Query(ctx,
		`SELECT id, COALESCE(connector_id,''), COALESCE(power_kw,0)::float8, COALESCE(current_type,'')
		 FROM charger WHERE evse_uid=$1 AND NOT retired`, evseUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EVSEConnector
	for rows.Next() {
		var e EVSEConnector
		if err := rows.Scan(&e.ID, &e.ConnectorID, &e.PowerKW, &e.CurrentType); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ChargersForEVSEs is ChargersForEVSE for many refill points of one CPO in one
// query, keyed by evse_uid. EVSEs with no live charger are absent from the map.
func (s *Store) ChargersForEVSEs(ctx context.Context, cpoID string, evseUIDs []string) (map[string][]EVSEConnector, error) {
	out := make(map[string][]EVSEConnector, len(evseUIDs))
	if len(evseUIDs) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT evse_uid, id, COALESCE(connector_id,''), COALESCE(power_kw,0)::float8, COALESCE(current_type,'')
		 FROM charger WHERE cpo_id=$1 AND evse_uid = ANY($2) AND NOT retired`, cpoID, evseUIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid string
		var e EVSEConnector
		if err := rows.Scan(&uid, &e.ID, &e.ConnectorID, &e.PowerKW, &e.CurrentType); err != nil {
			return nil, err
		}
		out[uid] = append(out[uid], e)
	}
	return out, rows.Err()
}

// StatusWrite is one charger's status for UpsertStatuses.
type StatusWrite struct {
	ChargerID      int64
	Status         string
	AvailableCount int
}

// UpsertStatuses is UpsertStatus for many chargers in one statement (and one
// commit). A charger listed twice keeps its last entry, since one INSERT ... ON
// CONFLICT cannot update the same row twice.
func (s *Store) UpsertStatuses(ctx context.Context, ws []StatusWrite) error {
	if len(ws) == 0 {
		return nil
	}
	last := make(map[int64]int, len(ws))
	for i, w := range ws {
		last[w.ChargerID] = i
	}
	ids := make([]int64, 0, len(last))
	sts := make([]string, 0, len(last))
	avs := make([]int32, 0, len(last))
	for i, w := range ws {
		if last[w.ChargerID] != i {
			continue
		}
		ids = append(ids, w.ChargerID)
		sts = append(sts, w.Status)
		avs = append(avs, int32(w.AvailableCount))
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO charger_status (charger_id, status, available_count, updated_at)
		SELECT u.id, u.status, u.avail, now()
		FROM unnest($1::bigint[], $2::text[], $3::int[]) AS u(id, status, avail)
		ON CONFLICT (charger_id) DO UPDATE SET
			status=EXCLUDED.status, available_count=EXCLUDED.available_count, updated_at=now()`,
		ids, sts, avs)
	return err
}

func (s *Store) UpsertStatus(ctx context.Context, chargerID int64, status string, availableCount int) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO charger_status (charger_id, status, available_count, updated_at)
		VALUES ($1,$2,$3, now())
		ON CONFLICT (charger_id) DO UPDATE SET
			status=EXCLUDED.status, available_count=EXCLUDED.available_count, updated_at=now()`,
		chargerID, status, availableCount)
	return err
}

// EnsureStatus gives a charger an empty status row if it has none, and leaves
// an existing status (and its updated_at) alone.
func (s *Store) EnsureStatus(ctx context.Context, chargerID int64) error {
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO charger_status (charger_id, status, available_count, updated_at)
		VALUES ($1, '', 0, now())
		ON CONFLICT (charger_id) DO NOTHING`, chargerID)
	return err
}

// RefreshTarget is a charger the Monta crawl should refresh next.
type RefreshTarget struct {
	ID          int64
	EVSEUID     string
	PowerKW     float64
	CurrentType string
}

// ChargersToRefresh returns a CPO's chargers ordered by least-recently-statused
// first (NULLs first), so a paced crawl cycles through all of them — whether or
// not they ended up with a price last time (status is always written).
func (s *Store) ChargersToRefresh(ctx context.Context, cpoID string, limit int) ([]RefreshTarget, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT c.id, c.evse_uid, COALESCE(c.power_kw,0)::float8, COALESCE(c.current_type,'')
		FROM charger c
		LEFT JOIN charger_status st ON st.charger_id = c.id
		WHERE c.cpo_id = $1 AND NOT c.private AND NOT c.retired
		ORDER BY st.updated_at ASC NULLS FIRST
		LIMIT $2`, cpoID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RefreshTarget
	for rows.Next() {
		var t RefreshTarget
		if err := rows.Scan(&t.ID, &t.EVSEUID, &t.PowerKW, &t.CurrentType); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- Tariff versioning (SCD Type 2) ----

// CurrentTariffHash returns the hash of the charger's current (open) tariff
// version. found is false when there is no open version yet.
func (s *Store) CurrentTariffHash(ctx context.Context, chargerID int64) (hash string, found bool, err error) {
	err = s.Pool.QueryRow(ctx,
		`SELECT tariff_hash FROM tariff_version WHERE charger_id=$1 AND observed_to IS NULL`,
		chargerID).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return hash, true, nil
}

// CurrentTariffRate returns the rate id (the published tariff's own id) and the
// headline euro price of the charger's open tariff version. found is false when
// there is no open version; headline is nil when the version is unpriced.
func (s *Store) CurrentTariffRate(ctx context.Context, chargerID int64) (ocpiID string, headline *float64, found bool, err error) {
	err = s.Pool.QueryRow(ctx,
		`SELECT coalesce(price_components->>'ocpi_id', ''), comparable_price_eur::float8
		 FROM tariff_version WHERE charger_id=$1 AND observed_to IS NULL`,
		chargerID).Scan(&ocpiID, &headline)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	return ocpiID, headline, true, nil
}

// TariffRate is the rate id and headline price of a charger's open tariff
// version, as CurrentTariffRate reports them.
type TariffRate struct {
	OCPIID   string
	Headline *float64
}

// CurrentTariffRates is CurrentTariffRate for many chargers in one query.
// Chargers without an open version are absent from the map.
func (s *Store) CurrentTariffRates(ctx context.Context, chargerIDs []int64) (map[int64]TariffRate, error) {
	out := make(map[int64]TariffRate, len(chargerIDs))
	if len(chargerIDs) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx,
		`SELECT charger_id, coalesce(price_components->>'ocpi_id', ''), comparable_price_eur::float8
		 FROM tariff_version WHERE charger_id = ANY($1) AND observed_to IS NULL`, chargerIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var r TariffRate
		if err := rows.Scan(&id, &r.OCPIID, &r.Headline); err != nil {
			return nil, err
		}
		out[id] = r
	}
	return out, rows.Err()
}

// TariffWrite is the payload for a new tariff version.
type TariffWrite struct {
	Hash              string
	Components        []byte // price_components jsonb (the normalized tariff)
	Comparable        *float64
	Prices            []byte // comparable_prices jsonb ({profile_key: price})
	Currency          string
	SourceLastUpdated *time.Time
}

// FillDerivedPrices sets the euro comparable figures on a charger's open tariff
// version, but ONLY when they are absent. It never touches a version that
// already has them, and never opens a new version: the published tariff has not
// changed, just our ability to express it in euros.
//
// This exists because comparable_price_eur is derived from the tariff AND an
// exchange rate. A foreign-currency tariff first seen while no rate was
// available is stored without it, and since the tariff content never changes the
// normal SCD2 path would skip it forever, leaving the charger permanently
// unranked. Returns whether a row was filled.
func (s *Store) FillDerivedPrices(ctx context.Context, chargerID int64, comparable float64, prices []byte) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE tariff_version
		   SET comparable_price_eur = $2,
		       comparable_prices    = $3
		 WHERE charger_id = $1
		   AND observed_to IS NULL
		   AND comparable_price_eur IS NULL`,
		chargerID, comparable, prices)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ReplaceTariff closes the current open version (if any) and inserts a new one,
// atomically. Call only when the hash has actually changed.
func (s *Store) ReplaceTariff(ctx context.Context, chargerID int64, w TariffWrite) error {
	prices := w.Prices
	if len(prices) == 0 {
		prices = []byte("{}")
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE tariff_version SET observed_to=now() WHERE charger_id=$1 AND observed_to IS NULL`,
			chargerID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO tariff_version
				(charger_id, tariff_hash, price_components, comparable_price_eur, comparable_prices, currency, observed_from, last_confirmed_at, source_last_updated)
			VALUES ($1,$2,$3,$4,$5,$6, now(), now(), $7)`,
			chargerID, w.Hash, w.Components, w.Comparable, prices, w.Currency, w.SourceLastUpdated)
		return err
	})
}

// A charger is flapping when its last flapVersions tariff versions all opened
// within flapWindow and hold only two different tariffs. A day and a night price
// published in turn stay well below that: 14 a week.
const (
	flapVersions = 20
	flapWindow   = 7 * 24 * time.Hour
)

// Flapping reports whether the charger keeps alternating between its open tariff
// and the one with newHash, and the headline price of the open one.
func (s *Store) Flapping(ctx context.Context, chargerID int64, newHash string) (flapping bool, open *float64, err error) {
	err = s.Pool.QueryRow(ctx, `
		WITH recent AS (
			SELECT tariff_hash, observed_from, observed_to, comparable_price_eur
			FROM tariff_version WHERE charger_id = $1
			ORDER BY observed_from DESC LIMIT $3)
		SELECT count(*) = $3 AND min(observed_from) > now() - $4::interval
		       AND count(DISTINCT tariff_hash) = 2 AND bool_or(tariff_hash = $2),
		       max(comparable_price_eur) FILTER (WHERE observed_to IS NULL)::float8
		FROM recent`, chargerID, newHash, flapVersions, flapWindow).Scan(&flapping, &open)
	return flapping, open, err
}

// ConfirmTariff bumps last_confirmed_at on one charger's open tariff version —
// used by the on-demand live lookup, which already knows the charger id.
func (s *Store) ConfirmTariff(ctx context.Context, chargerID int64) error {
	_, err := s.Pool.Exec(ctx,
		`UPDATE tariff_version SET last_confirmed_at = now() WHERE charger_id=$1 AND observed_to IS NULL`,
		chargerID)
	return err
}

// confirmEvery is how stale last_confirmed_at may get before a status push that
// re-observes the same price bumps it again. Status pushes repeat a price
// every minute or two; rewriting the row each time produced ~10k tariff_version
// updates a minute (dead tuples and WAL) to move a timestamp that is only read
// as "price last seen" and judged against a 48h staleness window.
const confirmEvery = 10 * time.Minute

// ConfirmTariffs is ConfirmTariff for many chargers in one statement, skipping
// versions confirmed within confirmEvery.
func (s *Store) ConfirmTariffs(ctx context.Context, chargerIDs []int64) error {
	if len(chargerIDs) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx,
		`UPDATE tariff_version SET last_confirmed_at = now()
		 WHERE charger_id = ANY($1) AND observed_to IS NULL
		   AND (last_confirmed_at IS NULL OR last_confirmed_at < now() - $2::interval)`,
		chargerIDs, confirmEvery)
	return err
}

// CloseCurrentTariff ends a charger's open tariff version, so the charger reads
// as unpriced from now on while its price history is kept. Used when a
// full-snapshot source stops publishing a usable price for a charger it still
// lists: without this the last version stays open forever and the charger keeps
// ranking on a price its operator has withdrawn (or on a €0 placeholder we have
// since learned not to trust). Reports whether a version was actually closed.
func (s *Store) CloseCurrentTariff(ctx context.Context, chargerID int64) (bool, error) {
	tag, err := s.Pool.Exec(ctx,
		`UPDATE tariff_version SET observed_to = now()
		 WHERE charger_id=$1 AND observed_to IS NULL`, chargerID)
	return tag.RowsAffected() > 0, err
}

// ConfirmTariffsSeen bumps last_confirmed_at to now() on the open tariff version
// of the given source's chargers whose EVSE was re-observed (with a price) in a
// pass — recording that the price is still current even when it didn't change.
// Scoped to the evse_uids actually seen, so a charger that dropped out of the
// feed is NOT falsely confirmed. A no-op on an empty set.
func (s *Store) ConfirmTariffsSeen(ctx context.Context, cpoID string, evseUIDs []string) error {
	if len(evseUIDs) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE tariff_version tv SET last_confirmed_at = now()
		FROM charger c
		WHERE tv.charger_id = c.id
		  AND tv.observed_to IS NULL
		  AND c.cpo_id = $1
		  AND c.evse_uid = ANY($2)`,
		cpoID, evseUIDs)
	return err
}

// ---- Ingestion run log ----

func (s *Store) StartRun(ctx context.Context, cpoID, kind string) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx,
		`INSERT INTO ingest_run (cpo_id, kind, started_at) VALUES ($1,$2, now()) RETURNING id`,
		cpoID, kind).Scan(&id)
	return id, err
}

// LastSuccess returns the finish time of the most recent error-free run of the
// given kind for a CPO. found is false when there has been no successful run.
func (s *Store) LastSuccess(ctx context.Context, cpoID, kind string) (t time.Time, found bool, err error) {
	err = s.Pool.QueryRow(ctx, `
		SELECT finished_at FROM ingest_run
		WHERE cpo_id=$1 AND kind=$2 AND error IS NULL AND finished_at IS NOT NULL
		ORDER BY finished_at DESC LIMIT 1`, cpoID, kind).Scan(&t)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return t, true, nil
}

func (s *Store) FinishRun(ctx context.Context, runID int64, rowsSeen, changes int, runErr error) error {
	var errStr *string
	if runErr != nil {
		e := runErr.Error()
		errStr = &e
	}
	_, err := s.Pool.Exec(ctx,
		`UPDATE ingest_run SET finished_at=now(), rows_seen=$2, changes=$3, error=$4 WHERE id=$1`,
		runID, rowsSeen, changes, errStr)
	return err
}

// ---- Query side (serves the app) ----

type NearbyCharger struct {
	ID           int64              `json:"id"`
	EVSEUID      string             `json:"evse_uid,omitempty"`
	CPOID        string             `json:"cpo_id"`
	Name         string             `json:"name"`
	Address      string             `json:"address"`
	Lat          float64            `json:"lat"`
	Lon          float64            `json:"lon"`
	PowerKW      float64            `json:"power_kw"`
	PlugType     string             `json:"plug_type"`
	CurrentType  string             `json:"current_type"`
	DistanceM    float64            `json:"distance_m"`
	Available    int                `json:"available_count"`
	PriceEUR     *float64           `json:"comparable_price_eur"` // headline (10–80% at this charger's power)
	SessionPrice *float64           `json:"session_price_eur,omitempty"`
	Prices       map[string]float64 `json:"comparable_prices"` // per-session profile prices
	Currency     string             `json:"currency"`
	StatusAt     *time.Time         `json:"status_updated_at"`
	Stale        bool               `json:"availability_stale"`         // status older than the freshness window
	Components   json.RawMessage    `json:"price_components,omitempty"` // structured tariff (client-side / request-time pricing)
	Reports      []report.Agg       `json:"reports,omitempty"`          // active community reports (set by the API layer)
	Avoid        bool               `json:"avoid,omitempty"`            // de-prioritised by corroborated flag reports
	DetourEUR    *float64           `json:"detour_eur,omitempty"`       // estimated round-trip detour cost (energy+time) when requested
	Private      bool               `json:"private,omitempty"`          // home / peer-to-peer charger (excluded from public search by default)
	// Provenance of the price, so the client can show how trustworthy/fresh it is.
	PriceUpdated *time.Time `json:"price_updated_at,omitempty"` // when this tariff was last confirmed (source's last_updated, else first observed)
	Source       string     `json:"source,omitempty"`           // operator / data-source name (cpo.name)
	SourceType   string     `json:"source_type,omitempty"`      // how we got it: ocpi (direct), road, monta, … → confidence
	// Cluster fields (set when co-located same-power chargers are grouped into one
	// row): counts over the group, and the individual members for drill-down. Zero
	// GroupTotal (omitted) means this row is a single charger, not a cluster.
	GroupTotal     int             `json:"group_total,omitempty"`
	GroupAvailable int             `json:"group_available,omitempty"`
	GroupBusy      int             `json:"group_busy,omitempty"`
	Members        []ClusterMember `json:"members,omitempty"`
}

// ClusterMember is one charger inside a location+power cluster (for drill-down).
type ClusterMember struct {
	ID      int64  `json:"id"`
	EVSEUID string `json:"evse_uid,omitempty"`
	Status  string `json:"status"` // "free" | "busy" | "unknown"
}

type NearbyQuery struct {
	Lat        float64 `json:"lat"`
	Lon        float64 `json:"lon"`
	RadiusM    float64 `json:"radius_m"`
	MinPowerKW float64 `json:"min_power_kw"` // 0 = no filter
	PlugType   string  `json:"plug_type"`    // "" = no filter
	OnlyAvail  bool    `json:"only_available"`
	Session    string  `json:"session"` // profile key to sort/return by; "" = headline
	// IncludePrivate keeps private (home / peer-to-peer) chargers in the results;
	// by default they're excluded from the public search.
	IncludePrivate bool `json:"include_private"`
	// StaleAfter: availability older than this counts as unknown (excluded when
	// OnlyAvail) and flagged Stale. Zero disables staleness handling.
	StaleAfter time.Duration `json:"stale_after"`
	Limit      int           `json:"limit"`
	// IncludeDuplicates keeps cross-source duplicates — a blanket location-only
	// register row (bnetza/irve) co-located with a richer priced+live source.
	// By default those register rows are hidden (charger.superseded, see RecomputeSuperseded).
	IncludeDuplicates bool `json:"include_duplicates"`
	// Cluster: the caller will group the rows by location+power afterwards, so the
	// query should return the full candidate set (priced AND unpriced) rather than
	// applying the priced-first corridor filter — priced preference is then decided
	// per cluster.
	Cluster bool `json:"cluster"`
}

// registerTypes are the location-only register sources (no price, no live
// status) whose rows are hidden where a richer source covers the same spot.
const registerTypes = `'bnetza','irve','antwerpen'`

// CheapestNearby returns candidate chargers within radius (and matching the
// filters), ordered by distance (nearest first), including the structured
// tariff so the caller can compute a request-time price and rank by a weighted
// price+detour cost. Limit caps the candidate pool. Each result carries the
// stored noon comparable + the per-session map as fallbacks.
func (s *Store) CheapestNearby(ctx context.Context, q NearbyQuery) ([]NearbyCharger, error) {
	if q.Limit <= 0 || q.Limit > 5000 {
		q.Limit = 300
	}
	staleSecs := q.StaleAfter.Seconds() // 0 -> staleness checks are no-ops

	// Availability freshness: see freshSQL.
	freshExpr := freshSQL("$8")

	query := fmt.Sprintf(`
		SELECT c.id, c.cpo_id, COALESCE(c.name,''), COALESCE(c.address,''),
		       ST_Y(c.geom::geometry), ST_X(c.geom::geometry),
		       COALESCE(c.power_kw,0)::float8, COALESCE(c.plug_type,''), COALESCE(c.current_type,''),
		       ST_Distance(c.geom, ST_SetSRID(ST_MakePoint($2,$1),4326)::geography) AS dist,
		       COALESCE(st.available_count,0),
		       tv.comparable_price_eur::float8, COALESCE(tv.comparable_prices,'{}'::jsonb), COALESCE(tv.currency,'EUR'),
		       st.updated_at,
		       (NOT %s) AS stale,
		       tv.price_components, c.private,
		       COALESCE(tv.source_last_updated, tv.observed_from), COALESCE(p.name,''), COALESCE(p.source_type,''),
			       COALESCE(c.evse_uid,'')
		FROM cand c
		LEFT JOIN charger_status st ON st.charger_id = c.id
		LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL
		LEFT JOIN cpo p ON p.id = c.cpo_id
		WHERE ST_DWithin(c.geom, ST_SetSRID(ST_MakePoint($2,$1),4326)::geography, $3)
		  AND (NOT $6 OR (COALESCE(st.available_count,0) > 0 AND %s))
		ORDER BY dist ASC
		LIMIT $7`, freshExpr, freshExpr)
	// Narrow to the nearest chargers on the charger table alone before joining
	// status and tariff: a 50 km search in the Randstad matched 82k chargers and
	// joined every one of them only to keep the nearest 3000. The candidates come
	// from a nearest-first (KNN) walk of the geo index that stops at the limit;
	// the radius is applied to those. Filtering the radius inside the walk instead makes the
	// planner compute the exact distance of every charger in the bounding box
	// first (168k around Amsterdam, ~0.6 s against ~0.07 s).
	//
	// "Available only" is filtered after that and can drop most of them, so it takes every
	// charger in the radius (LIMIT NULL = all). It, and a plug or power filter
	// that may match fewer chargers than the limit in the whole of Europe, keep
	// the radius in the walk: unbounded, a KNN walk would visit the whole table.
	var candidates *int
	radiusInWalk := "true"
	if q.OnlyAvail || q.PlugType != "" || q.MinPowerKW > 0 {
		radiusInWalk = "ST_DWithin(c.geom, ST_SetSRID(ST_MakePoint($2,$1),4326)::geography, $3)"
	}
	if !q.OnlyAvail {
		candidates = &q.Limit
	}
	query = `
		WITH cand AS MATERIALIZED (
			SELECT * FROM charger c
			WHERE NOT c.retired
			  AND ` + radiusInWalk + `
			  AND ($4 = 0 OR COALESCE(c.power_kw,0) >= $4)
			  AND ($5 = '' OR upper(replace(c.plug_type,'_','')) = upper(replace($5,'_','')))
			  AND ($9 OR NOT c.private)
			  AND ($10 OR NOT c.superseded)
			ORDER BY c.geom <-> ST_SetSRID(ST_MakePoint($2,$1),4326)::geography
			LIMIT $11)` + query

	rows, err := s.Pool.Query(ctx, query,
		q.Lat, q.Lon, q.RadiusM, q.MinPowerKW, q.PlugType, q.OnlyAvail, q.Limit, staleSecs, q.IncludePrivate, q.IncludeDuplicates, candidates)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NearbyCharger
	for rows.Next() {
		var n NearbyCharger
		var pricesJSON, componentsJSON []byte
		if err := rows.Scan(&n.ID, &n.CPOID, &n.Name, &n.Address, &n.Lat, &n.Lon,
			&n.PowerKW, &n.PlugType, &n.CurrentType, &n.DistanceM, &n.Available,
			&n.PriceEUR, &pricesJSON, &n.Currency, &n.StatusAt, &n.Stale, &componentsJSON, &n.Private,
			&n.PriceUpdated, &n.Source, &n.SourceType, &n.EVSEUID); err != nil {
			return nil, err
		}
		n.Prices = decodePrices(pricesJSON)
		n.Components = json.RawMessage(componentsJSON)
		if q.Session != "" {
			if v, ok := n.Prices[q.Session]; ok {
				n.SessionPrice = &v
			}
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetCharger returns one charger by id (for deep links / shareable URLs), with
// distance measured from the given origin (pass 0,0 for no origin → distance 0).
// Includes the structured tariff so the caller can compute a request-time price,
// like CheapestNearby.
func (s *Store) GetCharger(ctx context.Context, id int64, originLat, originLon float64, staleAfter time.Duration) (NearbyCharger, bool, error) {
	staleSecs := staleAfter.Seconds()
	freshExpr := freshSQL("$4")
	query := fmt.Sprintf(`
		SELECT c.id, c.cpo_id, COALESCE(c.name,''), COALESCE(c.address,''),
		       ST_Y(c.geom::geometry), ST_X(c.geom::geometry),
		       COALESCE(c.power_kw,0)::float8, COALESCE(c.plug_type,''), COALESCE(c.current_type,''),
		       CASE WHEN $2::float8 = 0 AND $3::float8 = 0 THEN 0
		            ELSE ST_Distance(c.geom, ST_SetSRID(ST_MakePoint($3::float8, $2::float8),4326)::geography) END AS dist,
		       COALESCE(st.available_count,0),
		       tv.comparable_price_eur::float8, COALESCE(tv.comparable_prices,'{}'::jsonb), COALESCE(tv.currency,'EUR'),
		       st.updated_at, (NOT %s) AS stale, tv.price_components, c.private,
		       COALESCE(tv.source_last_updated, tv.observed_from), COALESCE(p.name,''), COALESCE(p.source_type,'')
		FROM charger c
		LEFT JOIN charger_status st ON st.charger_id = c.id
		LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL
		LEFT JOIN cpo p ON p.id = c.cpo_id
		WHERE c.id = $1 AND NOT c.retired`, freshExpr)

	var n NearbyCharger
	var pricesJSON, componentsJSON []byte
	err := s.Pool.QueryRow(ctx, query, id, originLat, originLon, staleSecs).Scan(
		&n.ID, &n.CPOID, &n.Name, &n.Address, &n.Lat, &n.Lon,
		&n.PowerKW, &n.PlugType, &n.CurrentType, &n.DistanceM, &n.Available,
		&n.PriceEUR, &pricesJSON, &n.Currency, &n.StatusAt, &n.Stale, &componentsJSON, &n.Private,
		&n.PriceUpdated, &n.Source, &n.SourceType)
	if errors.Is(err, pgx.ErrNoRows) {
		return NearbyCharger{}, false, nil
	}
	if err != nil {
		return NearbyCharger{}, false, err
	}
	n.Prices = decodePrices(pricesJSON)
	n.Components = json.RawMessage(componentsJSON)
	return n, true, nil
}

// ChargersAlongRoute returns chargers within bufferM metres of the given route
// line (a WKT LINESTRING in lon lat order, SRID 4326), with DistanceM set to the
// off-route distance (how far the charger sits from the line). The caller prices
// each and ranks by price + deviation. Ordered by off-route distance.
//
// Priced chargers are preferred: the candidate set (capped at Limit) is filled
// with priced chargers only, so unpriced ones can't crowd out cheaper priced
// chargers a little further off the line. Unpriced chargers are returned only as
// a fallback, when the route has no priced chargers at all.
func (s *Store) ChargersAlongRoute(ctx context.Context, lineWKT string, bufferM float64, q NearbyQuery) ([]NearbyCharger, error) {
	if q.Limit <= 0 || q.Limit > 5000 {
		q.Limit = 300
	}
	staleSecs := q.StaleAfter.Seconds()
	freshExpr := freshSQL("$7")
	// $9 = include unpriced. When false, only chargers with a comparable price are
	// returned (so unpriced ones never displace priced candidates within Limit).
	query := fmt.Sprintf(`
		WITH route AS (SELECT ST_SetSRID(ST_GeomFromText($1),4326)::geography AS line)
		SELECT c.id, c.cpo_id, COALESCE(c.name,''), COALESCE(c.address,''),
		       ST_Y(c.geom::geometry), ST_X(c.geom::geometry),
		       COALESCE(c.power_kw,0)::float8, COALESCE(c.plug_type,''), COALESCE(c.current_type,''),
		       ST_Distance(c.geom, route.line) AS dist,
		       COALESCE(st.available_count,0),
		       tv.comparable_price_eur::float8, COALESCE(tv.comparable_prices,'{}'::jsonb), COALESCE(tv.currency,'EUR'),
		       st.updated_at, (NOT %s) AS stale, tv.price_components, c.private,
		       COALESCE(tv.source_last_updated, tv.observed_from), COALESCE(p.name,''), COALESCE(p.source_type,''),
			       COALESCE(c.evse_uid,'')
		FROM charger c
		CROSS JOIN route
		LEFT JOIN charger_status st ON st.charger_id = c.id
		LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL
		LEFT JOIN cpo p ON p.id = c.cpo_id
		WHERE NOT c.retired
		  AND ST_DWithin(c.geom, route.line, $2)
		  AND ($3 = 0 OR COALESCE(c.power_kw,0) >= $3)
		  AND ($4 = '' OR upper(replace(c.plug_type,'_','')) = upper(replace($4,'_','')))
		  AND (NOT $5 OR (COALESCE(st.available_count,0) > 0 AND %s))
		  AND ($8 OR NOT c.private)
		  AND ($9 OR tv.comparable_price_eur IS NOT NULL)
		ORDER BY dist ASC
		LIMIT $6`, freshExpr, freshExpr)

	fetch := func(includeUnpriced bool) ([]NearbyCharger, error) {
		// Unprepared on purpose: after five runs on a connection Postgres
		// switches a prepared statement to a generic plan, and for this query
		// (route length varies hugely) that plan is catastrophic — 0.2 s became
		// 14 s, and a long route ran for over ten minutes. Exec mode plans each
		// call with its real parameters.
		rows, err := s.Pool.Query(ctx, query, pgx.QueryExecModeExec,
			lineWKT, bufferM, q.MinPowerKW, q.PlugType, q.OnlyAvail, q.Limit, staleSecs, q.IncludePrivate, includeUnpriced)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []NearbyCharger
		for rows.Next() {
			var n NearbyCharger
			var pricesJSON, componentsJSON []byte
			if err := rows.Scan(&n.ID, &n.CPOID, &n.Name, &n.Address, &n.Lat, &n.Lon,
				&n.PowerKW, &n.PlugType, &n.CurrentType, &n.DistanceM, &n.Available,
				&n.PriceEUR, &pricesJSON, &n.Currency, &n.StatusAt, &n.Stale, &componentsJSON, &n.Private,
				&n.PriceUpdated, &n.Source, &n.SourceType, &n.EVSEUID); err != nil {
				return nil, err
			}
			n.Prices = decodePrices(pricesJSON)
			n.Components = json.RawMessage(componentsJSON)
			out = append(out, n)
		}
		return out, rows.Err()
	}

	// In cluster mode the caller groups by location+power and decides priced
	// preference per cluster, so return the full set (priced + unpriced) here.
	if q.Cluster {
		return fetch(true)
	}
	// Priced first; only if the whole route has none, fall back to unpriced so the
	// corridor isn't left empty.
	out, err := fetch(false)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return fetch(true)
	}
	return out, nil
}

func decodePrices(b []byte) map[string]float64 {
	m := map[string]float64{}
	if len(b) > 0 {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

type PricePoint struct {
	PriceEUR          *float64           `json:"comparable_price_eur"`
	Prices            map[string]float64 `json:"comparable_prices"`
	Components        json.RawMessage    `json:"price_components"` // the structured tariff (€/kWh, €/min, fees, restrictions)
	Currency          string             `json:"currency"`
	ObservedFrom      time.Time          `json:"observed_from"`
	ObservedTo        *time.Time         `json:"observed_to"`
	SourceLastUpdated *time.Time         `json:"source_last_updated"`
}

// ---- ChargerList: paginated explorer view (table) ----

// ChargerListColumn is the set of sortable columns for the explorer table.
// The empty string sorts by charger id (insertion order, the most recent
// ingests at the bottom). Other columns are aliased to a real expression in
// chargerListSortExpr.
type ChargerListColumn string

const (
	ChargerListColID        ChargerListColumn = "id"
	ChargerListColName      ChargerListColumn = "name"
	ChargerListColCity      ChargerListColumn = "city"
	ChargerListColPower     ChargerListColumn = "power"
	ChargerListColPlug      ChargerListColumn = "plug"
	ChargerListColCurrent   ChargerListColumn = "current"
	ChargerListColPrice     ChargerListColumn = "price"
	ChargerListColAvailable ChargerListColumn = "available"
	ChargerListColSource    ChargerListColumn = "source"
	ChargerListColUpdated   ChargerListColumn = "updated"
)

// ChargerListQuery is the explorer view's filter / sort / paginate input.
// All filter fields are AND-ed; a zero/empty value disables that filter.
type ChargerListQuery struct {
	Q              string            // free-text needle: name, address, city, postal, CPO id/name
	Source         string            // exact cpo id ("" = any)
	Country        string            // exact 2-letter country on the CPO ("" = any)
	PlugType       string            // OCPI connector standard ("" = any)
	CurrentType    string            // "AC" or "DC" ("" = any)
	MinPowerKW     float64           // 0 = no lower bound
	MaxPowerKW     float64           // 0 = no upper bound
	OnlyAvail      bool              // only chargers reporting >0 available connectors
	HasPrice       bool              // only chargers with an open tariff_version
	IncludePrivate bool              // include private (home/p2p) chargers
	Sort           ChargerListColumn // column to sort by ("" = id)
	Desc           bool              // sort descending (chargers without a value always sort last)
	Limit          int               // page size; 0 -> 50
	Offset         int               // rows to skip; for page N, Offset = (N-1)*Limit
}

// ChargerListResult is one page plus the unpaginated total under the same filter
// (for "Page X of Y" + a "loaded N of M" footer).
type ChargerListResult struct {
	Total   int              `json:"total"`
	Limit   int              `json:"limit"`
	Offset  int              `json:"offset"`
	Results []ChargerListRow `json:"results"`
}

// ChargerListRow is the explorer-view projection of a charger: the fields the
// table actually shows, in a flat shape that doesn't leak the geo/tariff
// internals (status, current tariff, location) of the NearbyCharger read model.
type ChargerListRow struct {
	ID          int64      `json:"id"`
	CPOID       string     `json:"cpo_id"`
	Source      string     `json:"source"`      // cpo.name
	SourceType  string     `json:"source_type"` // ocpi | road | monta | …
	Country     string     `json:"country"`     // cpo.country
	EVSEUID     string     `json:"evse_uid"`
	ConnectorID string     `json:"connector_id"`
	Name        string     `json:"name"`
	Address     string     `json:"address"`
	PostalCode  string     `json:"postal_code"`
	City        string     `json:"city"`
	Lat         float64    `json:"lat"`
	Lon         float64    `json:"lon"`
	PowerKW     float64    `json:"power_kw"`
	PlugType    string     `json:"plug_type"`
	CurrentType string     `json:"current_type"`
	Private     bool       `json:"private"`
	Available   *int       `json:"available_count"` // nil when no status has ever been recorded
	StatusAt    *time.Time `json:"status_updated_at"`
	PriceEUR    *float64   `json:"comparable_price_eur"`
	PriceAt     *time.Time `json:"price_updated_at"`
}

// chargerListSortExpr maps the public column key to a SQL expression. Any
// unknown key falls back to id (server order). All expressions must be
// NOT-NULL-safe for ORDER BY (NULLS LAST applied in the query).
func chargerListSortExpr(col ChargerListColumn) string {
	switch col {
	case ChargerListColName:
		return "lower(COALESCE(c.name,''))"
	case ChargerListColCity:
		return "lower(COALESCE(c.city,''))"
	case ChargerListColPower:
		return "COALESCE(c.power_kw,0)::float8"
	case ChargerListColPlug:
		return "lower(COALESCE(c.plug_type,''))"
	case ChargerListColCurrent:
		return "COALESCE(c.current_type,'')"
	case ChargerListColPrice:
		return "tv.comparable_price_eur::float8"
	case ChargerListColAvailable:
		return "COALESCE(st.available_count,0)"
	case ChargerListColSource:
		return "lower(COALESCE(p.name, p.id))"
	case ChargerListColUpdated:
		return "tv.last_confirmed_at"
	case ChargerListColID:
		return "c.id::text"
	}
	return "c.id"
}

// chargerSearchExpr is the text the explorer's free-text search looks in, one
// field per line so a match never spans two fields. It must stay identical to
// the expression of charger_search_trgm_ix (migration 00039) for that index to
// be used.
const chargerSearchExpr = `lower(COALESCE(c.name,'') || E'\n' || COALESCE(c.address,'') || E'\n' || COALESCE(c.city,'') || E'\n' || COALESCE(c.postal_code,'') || E'\n' || COALESCE(c.evse_uid,''))`

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// chargerListFilter builds the explorer's joins + WHERE clause and its arguments,
// shared by the page and the total so the two can't drift apart.
func chargerListFilter(q ChargerListQuery) (string, []any) {
	var args []any
	add := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	where := "WHERE NOT c.retired"
	if !q.IncludePrivate {
		where += " AND NOT c.private"
	}
	if n := strings.ToLower(strings.TrimSpace(q.Q)); n != "" {
		p := add("%" + likeEscaper.Replace(n) + "%")
		// The source is matched on its own, as a set of ids: an OR over two
		// tables would leave no index usable.
		where += ` AND (` + chargerSearchExpr + ` LIKE ` + p + `
			OR c.cpo_id = ANY(ARRAY(SELECT id FROM cpo WHERE lower(id) LIKE ` + p + ` OR lower(COALESCE(name,'')) LIKE ` + p + `)))`
	}
	if q.Source != "" {
		where += " AND c.cpo_id = " + add(q.Source)
	}
	if q.Country != "" {
		where += " AND c.cpo_id = ANY(ARRAY(SELECT id FROM cpo WHERE country = " + add(strings.ToUpper(q.Country)) + "))"
	}
	if q.PlugType != "" {
		where += " AND upper(replace(COALESCE(c.plug_type,''),'_','')) = upper(replace(" + add(q.PlugType) + ",'_',''))"
	}
	if q.CurrentType != "" {
		where += " AND COALESCE(c.current_type,'') = " + add(strings.ToUpper(q.CurrentType))
	}
	if q.MinPowerKW > 0 {
		where += " AND COALESCE(c.power_kw,0)::float8 >= " + add(q.MinPowerKW)
	}
	if q.MaxPowerKW > 0 {
		where += " AND COALESCE(c.power_kw,0)::float8 <= " + add(q.MaxPowerKW)
	}
	if q.OnlyAvail {
		where += " AND st.available_count > 0"
	}
	if q.HasPrice {
		where += " AND tv.comparable_price_eur IS NOT NULL"
	}
	return where, args
}

// chargerListFrom joins only the tables the filter or the sort needs: over a
// million rows, a join that decides nothing is most of the cost.
func chargerListFrom(q ChargerListQuery, sort ChargerListColumn) string {
	from := "FROM charger c"
	if q.OnlyAvail || sort == ChargerListColAvailable {
		from += " LEFT JOIN charger_status st ON st.charger_id = c.id"
	}
	if q.HasPrice || sort == ChargerListColPrice || sort == ChargerListColUpdated {
		from += " LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL"
	}
	if sort == ChargerListColSource {
		from += " LEFT JOIN cpo p ON p.id = c.cpo_id"
	}
	return from
}

// ChargerListTotal counts the chargers matching the filter (paging and sort are
// ignored), for the "Page 3 of 47" footer.
func (s *Store) ChargerListTotal(ctx context.Context, q ChargerListQuery) (int, error) {
	where, args := chargerListFilter(q)
	var total int
	err := s.Pool.QueryRow(ctx, "SELECT count(*) "+chargerListFrom(q, "")+" "+where, args...).Scan(&total)
	return total, err
}

// ChargerListPage returns one page of the explorer. It first finds the page's
// charger ids, sorting nothing wider than the sort key, and only then reads the
// columns the table shows, for those rows alone.
func (s *Store) ChargerListPage(ctx context.Context, q ChargerListQuery) ([]ChargerListRow, error) {
	if q.Limit <= 0 {
		q.Limit = 50
	}
	if q.Limit > 500 {
		q.Limit = 500
	}
	if q.Offset < 0 {
		q.Offset = 0
	}

	// Sorted by price, the priced chargers come first in either direction, and
	// those can be read in order from tariff_price_ix. Only a page that reaches
	// past them needs the full sort.
	if q.Sort == ChargerListColPrice && !q.HasPrice {
		priced := q
		priced.HasPrice = true
		ids, err := s.chargerListIDs(ctx, priced)
		if err != nil {
			return nil, err
		}
		if len(ids) == q.Limit {
			return s.chargerListRows(ctx, ids)
		}
	}
	ids, err := s.chargerListIDs(ctx, q)
	if err != nil {
		return nil, err
	}
	return s.chargerListRows(ctx, ids)
}

func (s *Store) chargerListIDs(ctx context.Context, q ChargerListQuery) ([]int64, error) {
	where, args := chargerListFilter(q)
	from := chargerListFrom(q, q.Sort)
	dir := orderDir(q.Desc)
	order := chargerListSortExpr(q.Sort) + " " + dir + " NULLS LAST, c.id " + dir
	switch {
	case q.Sort == "" || q.Sort == ChargerListColID:
		order = "c.id " + dir
	case q.Sort == ChargerListColName: // never NULL; a plain order matches charger_name_ix both ways
		order = chargerListSortExpr(q.Sort) + " " + dir + ", c.id " + dir
	case q.Sort == ChargerListColPrice && q.HasPrice:
		// No NULLs here: an inner join and a plain order match the index.
		from = strings.Replace(from, "LEFT JOIN tariff_version", "JOIN tariff_version", 1)
		order = "tv.comparable_price_eur " + dir + ", tv.charger_id " + dir
	}
	args = append(args, q.Limit, q.Offset)
	var ids []int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// The server's default cost is that of a spinning disk. With it a page far
		// down the list is planned as a sort of the whole table (4.4 s) instead of
		// a walk along the index of the sorted column (0.8 s).
		if _, err := tx.Exec(ctx, `SET LOCAL random_page_cost = 1.1`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, fmt.Sprintf("SELECT c.id %s %s ORDER BY %s LIMIT $%d OFFSET $%d",
			from, where, order, len(args)-1, len(args)), args...)
		if err != nil {
			return err
		}
		ids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	return ids, err
}

func (s *Store) chargerListRows(ctx context.Context, ids []int64) ([]ChargerListRow, error) {
	out := make([]ChargerListRow, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT c.id, c.cpo_id, COALESCE(p.name,''), COALESCE(p.source_type,''), COALESCE(p.country,''),
		       COALESCE(c.evse_uid,''), COALESCE(c.connector_id,''),
		       COALESCE(c.name,''), COALESCE(c.address,''), COALESCE(c.postal_code,''), COALESCE(c.city,''),
		       ST_Y(c.geom::geometry), ST_X(c.geom::geometry),
		       COALESCE(c.power_kw,0)::float8, COALESCE(c.plug_type,''), COALESCE(c.current_type,''),
		       c.private,
		       st.available_count, st.updated_at,
		       tv.comparable_price_eur::float8,
		       COALESCE(tv.last_confirmed_at, tv.observed_from)
		FROM unnest($1::bigint[]) WITH ORDINALITY AS want(id, pos)
		JOIN charger c ON c.id = want.id
		LEFT JOIN charger_status st ON st.charger_id = c.id
		LEFT JOIN tariff_version tv ON tv.charger_id = c.id AND tv.observed_to IS NULL
		LEFT JOIN cpo p ON p.id = c.cpo_id
		ORDER BY want.pos`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r ChargerListRow
		if err := rows.Scan(
			&r.ID, &r.CPOID, &r.Source, &r.SourceType, &r.Country,
			&r.EVSEUID, &r.ConnectorID,
			&r.Name, &r.Address, &r.PostalCode, &r.City,
			&r.Lat, &r.Lon,
			&r.PowerKW, &r.PlugType, &r.CurrentType,
			&r.Private,
			&r.Available, &r.StatusAt,
			&r.PriceEUR,
			&r.PriceAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func orderDir(desc bool) string {
	if desc {
		return "DESC"
	}
	return "ASC"
}

// PriceHistory returns every recorded tariff version for a charger, newest first.
func (s *Store) PriceHistory(ctx context.Context, chargerID int64) ([]PricePoint, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT comparable_price_eur::float8, COALESCE(comparable_prices,'{}'::jsonb), price_components, currency, observed_from, observed_to, source_last_updated
		FROM tariff_version WHERE charger_id=$1
		ORDER BY observed_from DESC`, chargerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PricePoint
	for rows.Next() {
		var p PricePoint
		var pricesJSON, componentsJSON []byte
		if err := rows.Scan(&p.PriceEUR, &pricesJSON, &componentsJSON, &p.Currency, &p.ObservedFrom, &p.ObservedTo, &p.SourceLastUpdated); err != nil {
			return nil, err
		}
		p.Prices = decodePrices(pricesJSON)
		p.Components = json.RawMessage(componentsJSON)
		out = append(out, p)
	}
	return out, rows.Err()
}
