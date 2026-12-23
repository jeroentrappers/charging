// Package ingest is the change-data-capture engine. Because the OCPI feeds only
// ever expose the *current* tariff, we manufacture history by polling: on every
// price pass we detect whether a connector's tariff content changed and, if so,
// close the previous version and open a new one (SCD Type 2).
//
// Two kinds of pass run on different cadences:
//   - availability: fetch Locations only, refresh status. Frequent (minutes).
//   - price:        fetch Locations + Tariffs, run the SCD2 diff. Rare (daily).
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/appmire/charging/internal/fx"
	"github.com/appmire/charging/internal/httperr"
	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/pricing"
	"github.com/appmire/charging/internal/source"
	"github.com/appmire/charging/internal/store"
)

// Kinds of ingestion pass (also stored in ingest_run.kind).
const (
	KindAvailability = "availability"
	KindPrice        = "price"
)

// Engine runs ingestion against the store.
type Engine struct {
	Store   *store.Store
	Log     *slog.Logger
	Vehicle pricing.Vehicle // reference car for the comparable session prices
	Limit   int             // max concurrent sources; 0 -> NumCPU

	// FX converts non-euro tariffs into the euro comparable price. Nil means no
	// conversion is available, in which case a non-euro tariff is stored with its
	// components but without a comparable price (see processTariff).
	FX *fx.Cache

	// OnRun, if set, is called after each pass for metrics. Safe for nil.
	OnRun func(cpoID, kind string, rowsSeen, changes int, dur time.Duration, err error)

	// OnSpoolStats, if set, receives the spool backlog / worker / failed counts
	// each autoscaler tick (for metrics). Safe for nil.
	OnSpoolStats func(backlog, workers, failed int)

	// TableArchiveDir, if set, gets a copy of each successfully-ingested table
	// push (latest per content hash) for offline inspection. Debug aid.
	TableArchiveDir string

	// inflight guards against running the same (source, kind) pass concurrently —
	// e.g. the startup catch-up racing a cron tick or an admin-triggered run.
	// That overlap caused duplicate-key churn on the SCD2 tariff path.
	inflight sync.Map

	// sigCache remembers the last-seen per-connector signature for each
	// (source, kind), so a pass only writes connectors that actually changed
	// since the previous poll — a "diff" of the feed. This keeps even frequent
	// polls of huge feeds (NL ≈ 226k connectors) cheap when little changed.
	sigMu    sync.Mutex
	sigCache map[string]map[string]uint64

	// mobLocks serializes Mobilithek pushes PER CPO (a table + status for the
	// same operator mustn't race the SCD2 path) while letting different CPOs
	// ingest in parallel — so the spool worker pool can actually scale out.
	mobLocks keyedMutex
}

// connectorSig hashes the fields a pass would write (identity + status, plus the
// tariff for a price pass). Unchanged signature ⇒ nothing to do for that row.
func connectorSig(c model.Connector, tariffHash string) uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%.2f\x00%s\x00%s\x00%s\x00%.6f\x00%.6f\x00%s\x00%s",
		c.EVSEUID, c.ConnectorID, c.EVSEStatus, c.PowerKW, c.PlugType, c.CurrentType,
		c.Name, c.Lat, c.Lon, c.TariffID, tariffHash)
	return h.Sum64()
}

func (e *Engine) prevSigs(key string) map[string]uint64 {
	e.sigMu.Lock()
	defer e.sigMu.Unlock()
	return e.sigCache[key]
}

func (e *Engine) storeSigs(key string, m map[string]uint64) {
	e.sigMu.Lock()
	defer e.sigMu.Unlock()
	if e.sigCache == nil {
		e.sigCache = map[string]map[string]uint64{}
	}
	e.sigCache[key] = m
}

func connKey(c model.Connector) string { return c.EVSEUID + "\x00" + c.ConnectorID }

// dropImplausible removes connectors with placeholder or impossible
// coordinates (see model.Connector.FixLocation), logging how many.
func (e *Engine) dropImplausible(cpoID, country string, conns []model.Connector) []model.Connector {
	kept, dropped := model.KeepPlausible(conns, country)
	if dropped > 0 {
		e.Log.Info("dropped connectors with implausible location", "cpo", cpoID, "dropped", dropped, "kept", len(kept))
	}
	return kept
}

// acquire reserves a (source, kind) pass. ok is false if one is already running;
// release frees it. Prevents concurrent passes of the same source+kind.
func (e *Engine) acquire(cpoID, kind string) (release func(), ok bool) {
	key := cpoID + "/" + kind
	if _, loaded := e.inflight.LoadOrStore(key, true); loaded {
		return func() {}, false
	}
	return func() { e.inflight.Delete(key) }, true
}

func NewEngine(st *store.Store, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{Store: st, Log: log, Vehicle: pricing.DefaultVehicle}
}

// RunAll runs a full price pass (which also refreshes availability) for every
// source concurrently (bounded). Used by the one-shot `-once` mode. A single
// source failure is logged and recorded, never aborting the others.
func (e *Engine) RunAll(ctx context.Context, sources []source.Source) error {
	limit := e.Limit
	if limit <= 0 {
		limit = runtime.NumCPU()
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(limit)
	for _, src := range sources {
		g.Go(func() error {
			if !src.Ready() {
				e.Log.Warn("skipping source without token", "cpo", src.CPO.ID)
				return nil
			}
			return e.RunPrices(ctx, src)
		})
	}
	return g.Wait()
}

// RunAvailability refreshes connector availability only (light path).
func (e *Engine) RunAvailability(ctx context.Context, src source.Source) error {
	release, ok := e.acquire(src.CPO.ID, KindAvailability)
	if !ok {
		e.Log.Info("skip pass: already running", "cpo", src.CPO.ID, "kind", KindAvailability)
		return nil
	}
	defer release()
	return e.recordRun(ctx, src.CPO.ID, KindAvailability, func() (int, int, error) {
		conns, err := withFetchRetry(ctx, e, src.CPO.ID, KindAvailability, func() ([]model.Connector, error) {
			return feedFor(src).Availability(ctx)
		})
		if err != nil {
			return 0, 0, fmt.Errorf("availability %s: %w", src.CPO.ID, err)
		}
		conns = e.dropImplausible(src.CPO.ID, src.CPO.Country, conns)
		// Compare with what is stored, not with what this pass wrote last time:
		// price passes, pushes and on-demand lookups write statuses too, and a
		// remembered value hid their writes, leaving a wrong status in place
		// until the feed's own value changed. Reading a source's statuses back
		// takes a fraction of a second even for DOT-NL's 200k connectors.
		stored, err := e.Store.ConnectorStatuses(ctx, src.CPO.ID)
		if err != nil {
			return len(conns), 0, fmt.Errorf("availability %s: stored statuses: %w", src.CPO.ID, err)
		}
		changed := 0
		for _, conn := range conns {
			k := store.ConnectorKey{EVSEUID: conn.EVSEUID, ConnectorID: conn.ConnectorID}
			// Nothing to write for a known connector whose status is unchanged,
			// or for which the feed states none. We keep no availability history,
			// so skipping it loses nothing.
			if old, ok := stored[k]; ok && (conn.EVSEStatus == old || conn.EVSEStatus == "") {
				continue
			}
			if _, err := e.upsertConnector(ctx, conn); err != nil {
				e.Log.Error("upsert connector", "cpo", src.CPO.ID,
					"evse", conn.EVSEUID, "connector", conn.ConnectorID, "err", err)
				continue // still differs from what is stored → retried next pass
			}
			stored[k] = conn.EVSEStatus
			changed++
		}
		if until, ok := statusFreshUntil(src.CPO.StatusCron, time.Now()); ok && len(conns) > 0 {
			if err := e.Store.MarkStatusFresh(ctx, src.CPO.ID, until); err != nil {
				e.Log.Error("mark status fresh", "cpo", src.CPO.ID, "err", err)
			}
		}
		return len(conns), changed, nil
	})
}

// Status heartbeat for polled sources. A poll writes only the statuses that
// changed, so a successful poll of a live feed also vouches for every status it
// left alone. It vouches for twice the poll interval (one missed or slow poll
// is tolerated), never less than minStatusWindow. Sources polled less often than
// maxLivePollInterval are not live feeds — a daily register or an hourly dump —
// and get no heartbeat, so their statuses age out as before.
const (
	minStatusWindow     = 15 * time.Minute
	maxLivePollInterval = 30 * time.Minute
)

func statusFreshUntil(statusCron string, now time.Time) (time.Time, bool) {
	iv := CronInterval(statusCron)
	if iv <= 0 || iv > maxLivePollInterval {
		return time.Time{}, false
	}
	w := 2 * iv
	if w < minStatusWindow {
		w = minStatusWindow
	}
	return now.Add(w), true
}

// RunPrices runs a full pass: refresh identity/availability and apply tariff
// change detection.
func (e *Engine) RunPrices(ctx context.Context, src source.Source) error {
	release, ok := e.acquire(src.CPO.ID, KindPrice)
	if !ok {
		e.Log.Info("skip pass: already running", "cpo", src.CPO.ID, "kind", KindPrice)
		return nil
	}
	defer release()
	return e.recordRun(ctx, src.CPO.ID, KindPrice, func() (int, int, error) {
		type full struct {
			conns   []model.Connector
			tariffs map[string]model.Tariff
		}
		f, err := withFetchRetry(ctx, e, src.CPO.ID, KindPrice, func() (full, error) {
			c, t, err := feedFor(src).Full(ctx)
			return full{c, t}, err
		})
		conns, tariffs := f.conns, f.tariffs
		partial := errors.Is(err, errPartialSnapshot)
		if partial {
			// Some of the source's requests failed: what did arrive is good, but
			// what is missing says nothing about the chargers it concerns.
			e.Log.Warn("partial snapshot: not retiring or withdrawing", "cpo", src.CPO.ID, "connectors", len(conns), "err", err)
		} else if err != nil {
			return 0, 0, fmt.Errorf("full pass %s: %w", src.CPO.ID, err)
		}
		// Dropped before the loop, so reconcileRetired sees them as absent and
		// retires any we stored before this check existed.
		conns = e.dropImplausible(src.CPO.ID, src.CPO.Country, conns)
		cacheKey := src.CPO.ID + "/" + KindPrice
		// A complete list of a source's chargers is also a complete list of its
		// prices, so a charger this pass listed WITHOUT a usable tariff has no
		// published price, and any version we still hold open for it is closed.
		//
		// Guarded on the pass having returned SOME tariff: several feeds fetch
		// their prices from a second file or module on a best-effort basis (Road's
		// tariffs.json, an OCPI tariffs module that answers "not supported"), so a
		// pass with no tariffs at all is far more likely to be a publisher outage
		// than every operator withdrawing its price at once. Push/delta sources
		// are excluded outright: there, absence means "no update sent".
		closeWithdrawn := fullSnapshotSource(src.CPO.SourceType) && len(tariffs) > 0 && !partial
		prev := e.prevSigs(cacheKey)
		next := make(map[string]uint64, len(conns))
		changes := 0
		// EVSEs re-observed with a price this pass — bulk-confirmed at the end so
		// a stable-but-still-published price counts as "confirmed now", including
		// the ones the signature cache skips below (whose price didn't change).
		var pricedSeen []string
		withdrawn := 0 // prices closed because the source no longer publishes one
		for _, conn := range conns {
			// Include the tariff content in the signature, so a row is reprocessed
			// when its identity, status, OR price changes.
			tariffHash := ""
			if conn.TariffID != "" {
				if t, ok := tariffs[conn.TariffID]; ok {
					tariffHash = t.Hash()
					pricedSeen = append(pricedSeen, conn.EVSEUID)
				}
			}
			k := connKey(conn)
			sigHash := tariffHash
			if sigHash == "" && closeWithdrawn {
				// "No price, withdrawal applied" must differ from "no price, but
				// this pass had none for anyone": otherwise an unpriced charger
				// first seen during a tariff outage is skipped here afterwards
				// and its withdrawn price never closes.
				sigHash = "withdrawn"
			}
			sig := connectorSig(conn, sigHash)
			if old, ok := prev[k]; ok && old == sig {
				next[k] = sig // unchanged identity + status + tariff — skip all DB work
				continue
			}
			id, err := e.upsertConnector(ctx, conn)
			if err != nil {
				e.Log.Error("upsert connector", "cpo", src.CPO.ID,
					"evse", conn.EVSEUID, "connector", conn.ConnectorID, "err", err)
				continue // don't cache → retry next pass
			}
			ch, err := e.processTariff(ctx, id, conn, tariffs)
			if err != nil {
				e.Log.Error("process tariff", "cpo", src.CPO.ID,
					"evse", conn.EVSEUID, "connector", conn.ConnectorID, "err", err)
				continue
			}
			if ch {
				changes++
			}
			if closeWithdrawn && tariffHash == "" {
				closed, cerr := e.Store.CloseCurrentTariff(ctx, id)
				if cerr != nil {
					e.Log.Error("close tariff", "cpo", src.CPO.ID,
						"evse", conn.EVSEUID, "connector", conn.ConnectorID, "err", cerr)
					continue
				}
				if closed {
					withdrawn++
					changes++
				}
			}
			next[k] = sig
		}
		e.storeSigs(cacheKey, next)
		if err := e.Store.ConfirmTariffsSeen(ctx, src.CPO.ID, pricedSeen); err != nil {
			e.Log.Error("confirm tariffs", "cpo", src.CPO.ID, "err", err)
		}
		if withdrawn > 0 {
			e.Log.Info("price withdrawn", "cpo", src.CPO.ID, "chargers", withdrawn)
		}
		if !partial {
			e.reconcileRetired(ctx, src, conns)
		}
		return len(conns), changes, nil
	})
}

// fullSnapshotSource reports whether a source type delivers a COMPLETE list of
// its chargers on every full pass — the precondition for pruning absent ones.
// Push/delta (mobilithek) feeds do not, so they are excluded. Monta's price pass
// pages through the whole AFIR charge-point list for its country, so it is a
// full snapshot even though its status crawl is not; without pruning, the EVSEs
// Monta renumbered in 2026-07 stayed live next to their new ids.
func fullSnapshotSource(t string) bool {
	switch t {
	case "ocpi", "ocpi_file", "ocpi_file_gz", "datex", "datex_afir", "bnetza", "irve", "antwerpen", "oicp", "sfoe", "fintraffic", "eipa", "econtrol", "ecomovement", "monta":
		return true
	default:
		return false
	}
}

// reconcileRetired soft-retires chargers a full-snapshot source stopped
// publishing (and revives any that returned). It is a no-op for non-snapshot
// sources, and is guarded so a truncated/empty feed can't wipe a source: if the
// pass returned no rows, or fewer than half of what we currently hold, it skips
// and logs instead of pruning.
func (e *Engine) reconcileRetired(ctx context.Context, src source.Source, conns []model.Connector) {
	if !fullSnapshotSource(src.CPO.SourceType) {
		return
	}
	e.retireAbsent(ctx, src.CPO.ID, conns, time.Time{})
}

// retireAbsent retires the source's chargers missing from conns, a complete
// listing of what it publishes, and revives returning ones. A feed that is
// empty or under half of what we hold is taken as truncated and skipped.
// Chargers seen at or after notSeenSince (zero: none) are spared.
func (e *Engine) retireAbsent(ctx context.Context, cpoID string, conns []model.Connector, notSeenSince time.Time) {
	active, err := e.Store.CountActiveChargers(ctx, cpoID)
	if err != nil {
		e.Log.Error("retire: count active", "cpo", cpoID, "err", err)
		return
	}
	if len(conns) == 0 || (active > 0 && len(conns)*2 < active) {
		e.Log.Warn("retire: skipped, feed too small vs stored",
			"cpo", cpoID, "feed", len(conns), "active", active)
		return
	}
	seenE := make([]string, len(conns))
	seenC := make([]string, len(conns))
	for i, c := range conns {
		seenE[i], seenC[i] = c.EVSEUID, c.ConnectorID
	}
	retired, revived, err := e.Store.RetireAbsentChargersSince(ctx, cpoID, seenE, seenC, notSeenSince)
	if err != nil {
		e.Log.Error("retire: reconcile", "cpo", cpoID, "err", err)
		return
	}
	if retired > 0 || revived > 0 {
		e.Log.Info("retire: reconciled", "cpo", cpoID, "retired", retired, "revived", revived, "feed", len(conns))
	}
}

// recordRun wraps a pass with run-log bookkeeping, logging, and the metrics hook.
func (e *Engine) recordRun(ctx context.Context, cpoID, kind string, fn func() (rowsSeen, changes int, err error)) (err error) {
	start := time.Now()
	runID, startErr := e.Store.StartRun(ctx, cpoID, kind)
	if startErr != nil {
		return fmt.Errorf("start run %s/%s: %w", cpoID, kind, startErr)
	}
	rowsSeen, changes, err := fn()
	// Record the end even when the pass was cancelled by a shutdown: with the
	// pass's own (cancelled) context the row was left unfinished forever and
	// looked like a pass still running.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	// Feed URLs can carry a credential (in the path or the query) and fetch
	// errors quote them; the run log is shown on the public status page.
	err = httperr.Redact(err)
	if ferr := e.Store.FinishRun(fctx, runID, rowsSeen, changes, err); ferr != nil {
		e.Log.Error("finish run", "cpo", cpoID, "kind", kind, "err", ferr)
	}
	dur := time.Since(start)
	e.Log.Info("ingest pass complete", "cpo", cpoID, "kind", kind,
		"connectors", rowsSeen, "tariff_changes", changes, "dur", dur, "err", err)
	if e.OnRun != nil {
		e.OnRun(cpoID, kind, rowsSeen, changes, dur, err)
	}
	return err
}

// IngestOCPI upserts a set of connectors and applies SCD2 tariff change
// detection — the shared path for pulled feeds and OCPI push receivers. Returns
// the number of tariff versions recorded.
func (e *Engine) IngestOCPI(ctx context.Context, conns []model.Connector, tariffs map[string]model.Tariff) (int, error) {
	changes := 0
	pricedSeen := map[string][]string{} // cpo_id -> evse_uids re-observed with a price
	conns, _ = model.KeepPlausible(conns, "")
	for _, conn := range conns {
		id, err := e.upsertConnector(ctx, conn)
		if err != nil {
			return changes, err
		}
		if conn.TariffID != "" {
			if _, ok := tariffs[conn.TariffID]; ok {
				pricedSeen[conn.CPOID] = append(pricedSeen[conn.CPOID], conn.EVSEUID)
			}
		}
		ch, err := e.processTariff(ctx, id, conn, tariffs)
		if err != nil {
			return changes, err
		}
		if ch {
			changes++
		}
	}
	for cpoID, evses := range pricedSeen {
		if err := e.Store.ConfirmTariffsSeen(ctx, cpoID, evses); err != nil {
			e.Log.Error("confirm tariffs", "cpo", cpoID, "err", err)
		}
	}
	return changes, nil
}

// upsertConnector refreshes a connector's identity and current availability.
func (e *Engine) upsertConnector(ctx context.Context, conn model.Connector) (int64, error) {
	id, err := e.Store.UpsertCharger(ctx, conn)
	if err != nil {
		return 0, fmt.Errorf("upsert charger: %w", err)
	}
	if conn.EVSEStatus == "" {
		// The feed carries no status for this connector (a location-only pass,
		// or a static table whose status comes from elsewhere — Monta's crawl,
		// a Mobilithek push). Keep what we have: overwriting it with "" wiped
		// the crawl's statuses every day. A kept status still ages out through
		// its updated_at, which this does not touch.
		if err := e.Store.EnsureStatus(ctx, id); err != nil {
			return 0, fmt.Errorf("ensure status: %w", err)
		}
		return id, nil
	}
	avail := 0
	if conn.Available() {
		avail = 1
	}
	if err := e.Store.UpsertStatus(ctx, id, conn.EVSEStatus, avail); err != nil {
		return 0, fmt.Errorf("upsert status: %w", err)
	}
	return id, nil
}

// RecordLive persists a single charger's live reading (status + optional
// tariff) using the same SCD2 change-detection as the crawlers. The on-demand
// live-status endpoint uses it so a live lookup enriches stored history AND
// bumps charger_status.updated_at — which the crawl orders by, so a
// just-refreshed EVSE is naturally deprioritized rather than re-polled.
func (e *Engine) RecordLive(ctx context.Context, chargerID int64, conn model.Connector, status string, tar *model.Tariff) error {
	avail := 0
	if status == "AVAILABLE" {
		avail = 1
	}
	if err := e.Store.UpsertStatus(ctx, chargerID, status, avail); err != nil {
		return err
	}
	if tar != nil {
		if _, err := e.processTariff(ctx, chargerID, conn, map[string]model.Tariff{conn.TariffID: *tar}); err != nil {
			return err
		}
		// A live lookup re-observed the price — confirm it even if unchanged, so
		// the freshness reflects the check (processTariff no-ops when unchanged).
		if err := e.Store.ConfirmTariff(ctx, chargerID); err != nil {
			return err
		}
	}
	return nil
}

// euroPrices derives a tariff's euro figures for a charger: the headline
// comparable and the per-session price matrix. Both are nil when the tariff's
// currency cannot be converted (see processTariff).
func (e *Engine) euroPrices(ctx context.Context, tar model.Tariff, conn model.Connector) (*float64, map[string]float64) {
	rate, convertible := e.toEUR(ctx, 1, tar.Currency)
	if !convertible {
		return nil, nil
	}
	var comparable *float64
	if c, ok := pricing.Headline(tar, conn.PowerKW, conn.CurrentType, e.Vehicle); ok {
		c *= rate
		comparable = &c
	}
	prices := pricing.AllPrices(tar, conn.PowerKW, conn.CurrentType, e.Vehicle)
	if rate != 1 {
		for k, v := range prices {
			prices[k] = v * rate
		}
	}
	return comparable, prices
}

// processStatusTariff applies a tariff carried on a status push. Status pushes
// publish only the tier in force at that moment, while the table push for the
// same rate carries the whole schedule (UFC publishes day and night per-minute
// tiers, and its night status pushes drop the daytime idle fee). Applying each
// as it arrived opened a new version on every push, alternating forever.
//
// So for the rate the charger already holds, a status tariff only versions when
// the headline price moves: that is what a status push reliably tells us. Long-
// session fees are left to the table push, whose full schedule wins. A different
// rate still versions as usual.
func (e *Engine) processStatusTariff(ctx context.Context, id int64, conn model.Connector, tar model.Tariff) (bool, error) {
	curID, curHeadline, found, err := e.Store.CurrentTariffRate(ctx, id)
	if err != nil {
		return false, fmt.Errorf("current tariff rate: %w", err)
	}
	return e.processStatusTariffFrom(ctx, id, conn, tar, store.TariffRate{OCPIID: curID, Headline: curHeadline}, found)
}

// processStatusTariffFrom is processStatusTariff with the charger's open rate
// already loaded (in bulk, by applyStatuses).
func (e *Engine) processStatusTariffFrom(ctx context.Context, id int64, conn model.Connector, tar model.Tariff, cur store.TariffRate, found bool) (bool, error) {
	tar = pricing.Check(conn.CPOID, tar)
	if found && cur.OCPIID == tar.OCPIID && cur.Headline != nil {
		if headline, _ := e.euroPrices(ctx, tar, conn); headline != nil && math.Abs(*headline-*cur.Headline) < 1e-4 {
			return false, nil
		}
	}
	return e.processTariff(ctx, id, conn, map[string]model.Tariff{tar.OCPIID: tar})
}

// overlayOwned reports whether the charger's open tariff was written by an
// operator overlay (eliso), which another source's push must not replace.
// Monta publishes its own rate for eliso's EVSEs and the overlay writes eliso's
// price onto the same rows, so letting both through flipped those chargers
// between the two prices on every push.
func (e *Engine) overlayOwned(ctx context.Context, id int64) (bool, error) {
	curID, _, found, err := e.Store.CurrentTariffRate(ctx, id)
	if err != nil {
		return false, fmt.Errorf("current tariff rate: %w", err)
	}
	return found && overlayRate(curID), nil
}

func overlayRate(rateID string) bool { return strings.HasPrefix(rateID, elisoTariffPrefix) }

// processTariff applies SCD2 change detection for one connector's tariff.
// It returns whether a new tariff version was recorded.
//
// Honesty: a missing tariff_id (or a tariff absent from this feed) is treated
// as "unknown" and leaves history untouched — we do NOT close the open version,
// since a transient feed gap must not look like a price withdrawal.
// toEUR returns the factor that turns an amount in the tariff's currency into
// euros, and whether a euro comparable can be produced at all. Euro tariffs (and
// feeds that state no currency — every one of those quotes euros) pass through
// with a factor of 1 and never depend on the FX feed.
func (e *Engine) toEUR(ctx context.Context, amount float64, currency string) (float64, bool) {
	if c := strings.ToUpper(strings.TrimSpace(currency)); c == "" || c == "EUR" {
		return amount, true
	}
	return e.FX.ToEUR(ctx, amount, currency)
}

// fillMissingEuroPrices backfills the derived euro figures of an already-stored,
// unchanged tariff. It is a no-op for euro tariffs (which always got them) and
// whenever conversion still isn't possible.
func (e *Engine) fillMissingEuroPrices(ctx context.Context, id int64, conn model.Connector, tar model.Tariff) error {
	if c := strings.ToUpper(strings.TrimSpace(tar.Currency)); c == "" || c == "EUR" {
		return nil
	}
	rate, ok := e.toEUR(ctx, 1, tar.Currency)
	if !ok {
		return nil
	}
	comparable, ok := pricing.Headline(tar, conn.PowerKW, conn.CurrentType, e.Vehicle)
	if !ok {
		return nil
	}
	prices := pricing.AllPrices(tar, conn.PowerKW, conn.CurrentType, e.Vehicle)
	for k, v := range prices {
		prices[k] = v * rate
	}
	pricesJSON, err := json.Marshal(prices)
	if err != nil {
		return fmt.Errorf("marshal prices: %w", err)
	}
	if _, err := e.Store.FillDerivedPrices(ctx, id, comparable*rate, pricesJSON); err != nil {
		return fmt.Errorf("fill derived prices: %w", err)
	}
	return nil
}

func (e *Engine) processTariff(ctx context.Context, id int64, conn model.Connector, tariffs map[string]model.Tariff) (bool, error) {
	if conn.TariffID == "" {
		return false, nil
	}
	tar, ok := tariffs[conn.TariffID]
	if !ok {
		return false, nil
	}

	tar = pricing.Check(conn.CPOID, tar)
	newHash := tar.Hash()
	curHash, found, err := e.Store.CurrentTariffHash(ctx, id)
	if err != nil {
		return false, fmt.Errorf("current tariff hash: %w", err)
	}
	if found && curHash == newHash {
		// The published tariff is unchanged — but the stored euro figures are
		// derived from it AND an exchange rate, so a foreign-currency tariff first
		// seen while no rate was available still has none. Fill those in now
		// (in place, without opening a new version); otherwise it would sort as
		// unpriced forever, since its content never changes.
		return false, e.fillMissingEuroPrices(ctx, id, conn, tar)
	}
	if found && !overlayRate(tar.OCPIID) {
		// Only reached when the tariff changed, so the extra lookup is rare.
		if owned, err := e.overlayOwned(ctx, id); err != nil {
			return false, err
		} else if owned {
			return false, nil // the operator's own overlay price wins over a broker's rate
		}
	}

	components, err := tar.Components()
	if err != nil {
		return false, fmt.Errorf("marshal components: %w", err)
	}

	// Headline (default sort) + the per-session comparison matrix. Both are euro
	// amounts (comparable_price_eur), so a tariff quoted in another currency is
	// converted at the ECB daily reference rate: a Polish 2.40 PLN/kWh tariff
	// ranked as 2.40 EUR/kWh would misprice it more than fourfold. The published
	// components are stored unchanged, in their own currency — only the derived
	// comparable is euro-normalised.
	//
	// When no rate is available (FX unset, an unknown currency, or a rate set too
	// old to trust), such a tariff is deliberately stored WITHOUT a comparable
	// price: it shows its real published tariff and sorts as unpriced, rather
	// than being ranked at a made-up parity.
	comparable, prices := e.euroPrices(ctx, tar, conn)
	pricesJSON := []byte("{}")
	if prices != nil {
		var err error
		if pricesJSON, err = json.Marshal(prices); err != nil {
			return false, fmt.Errorf("marshal prices: %w", err)
		}
	}

	if found {
		// A source that alternates between two tariffs (two entries for one charge
		// point, or a fee that comes and goes with every push) would open a version
		// each time. Hold the dearer of the two, so nobody pays more than shown.
		flapping, held, err := e.Store.Flapping(ctx, id, newHash)
		if err != nil {
			return false, fmt.Errorf("check flapping: %w", err)
		}
		if flapping && (comparable == nil || held != nil && *comparable <= *held+1e-4) {
			return false, nil
		}
	}

	var srcUpdated *time.Time
	if !tar.LastUpdated.IsZero() {
		t := tar.LastUpdated
		srcUpdated = &t
	}

	if err := e.Store.ReplaceTariff(ctx, id, store.TariffWrite{
		Hash:              newHash,
		Components:        components,
		Comparable:        comparable,
		Prices:            pricesJSON,
		Currency:          tar.Currency,
		SourceLastUpdated: srcUpdated,
	}); err != nil {
		return false, fmt.Errorf("replace tariff: %w", err)
	}
	return true, nil
}
