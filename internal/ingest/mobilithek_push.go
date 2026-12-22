package ingest

import (
	"context"
	"errors"
	"strings"

	"github.com/appmire/charging/internal/datex"
	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/store"
)

// IngestMobilithekPush ingests one Mobilithek consumer-push packet (AFIR DATEX II
// JSON). One endpoint receives all pushes; we dispatch on the publication type:
//   - table  → full static snapshot: upsert connectors + ad-hoc tariffs (SCD2)
//   - status → live availability (+ price update) by refill-point id
//
// The CPO is derived from the payload's publicationCreator, and a minimal cpo
// row is ensured (disabled — push sources aren't polled) so chargers attribute
// to the right operator/country. Returns the publication kind + rows touched.
func (e *Engine) IngestMobilithekPush(ctx context.Context, data []byte) (kind string, n int, err error) {
	// Non-DATEX overlay feeds pushed to the same endpoint are dispatched first;
	// the eliso parsers only claim a payload that clearly matches their shape, so
	// AFIR DATEX II (XML/JSON) falls through untouched.
	if handled, k, n, ierr := e.tryElisoOverlay(ctx, data); handled {
		return k, n, ierr
	}

	// Parse outside any lock so workers decode (big XML/JSON) in parallel.
	doc, err := datex.ParseAFIR(data) // XML (LISY/broker) or JSON encoding
	if err != nil {
		return "", 0, err
	}
	if doc.Kind == "" { // synthetic test / unknown publication — nothing to ingest
		return "", 0, nil
	}

	cpoID := mobilithekCPOID(doc.Creator)
	// Serialize per CPO: a table + status (or two tables) for the same operator
	// mustn't race the SCD2 tariff path. Different CPOs proceed in parallel.
	defer e.mobLocks.lock(cpoID)()
	e.seedAndHeartbeat(ctx, cpoID, doc.Operator, doc.Creator)

	switch doc.Kind {
	case "table":
		n, err = e.applyTable(ctx, cpoID, doc.Connectors, doc.Tariffs)
		e.Log.Info("mobilithek push ingested", "cpo", cpoID, "kind", "table", "connectors", len(doc.Connectors), "tariff_changes", n, "err", err)
		return "table", n, err
	case "status":
		n, err = e.applyStatuses(ctx, cpoID, doc.Statuses)
		e.Log.Info("mobilithek push ingested", "cpo", cpoID, "kind", "status", "updates", len(doc.Statuses), "rows", n, "err", err)
		return "status", n, err
	}
	return doc.Kind, 0, nil
}

// IngestMobilithekBatch parses many push bodies and applies them coalesced (the
// storm fix). eliso overlays are applied per item; DATEX docs are merged per CPO
// and applied once. Convenience wrapper over applyDocsBatch (mainly for tests /
// non-spool callers); the spool worker parses once itself and calls
// applyDocsBatch directly so it can quarantine bad payloads.
func (e *Engine) IngestMobilithekBatch(ctx context.Context, bodies [][]byte) (n int, err error) {
	var docs []*datex.AFIRDoc
	for _, body := range bodies {
		if handled, _, rows, ierr := e.tryElisoOverlay(ctx, body); handled {
			if ierr == nil {
				n += rows
			}
			continue
		}
		doc, derr := datex.ParseAFIR(body)
		if derr != nil || doc.Kind == "" {
			continue
		}
		docs = append(docs, doc)
	}
	rows, err := e.applyDocsBatch(ctx, docs)
	return n + rows, err
}

// applyDocsBatch coalesces already-parsed DATEX docs per CPO — the heart of the
// storm fix. It buckets docs by their real creator CPO and, per CPO, merges the
// deltas (latest wins per refill point / per connector) so a burst of small
// status pushes collapses into ONE ingest under ONE lock with a single CPO seed
// + heartbeat, instead of N serialized round-trip-heavy ingests. Bucketing is by
// each doc's own creator, so it's correct no matter how the caller grouped them.
//
// A non-nil error means the database was unavailable for part of the batch: the
// caller should apply the whole batch again later (applying twice is harmless).
func (e *Engine) applyDocsBatch(ctx context.Context, docs []*datex.AFIRDoc) (n int, err error) {
	type merged struct {
		operator string
		creator  datex.AFIRCreator
		conns    map[string]model.Connector        // key: connKey (evse+connector)
		tariffs  map[string]model.Tariff           // ad-hoc tariffs referenced by conns
		statuses map[string]datex.AFIRStatusUpdate // key: EVSEUID, latest wins
	}
	byCPO := map[string]*merged{}
	get := func(id string) *merged {
		m := byCPO[id]
		if m == nil {
			m = &merged{conns: map[string]model.Connector{}, tariffs: map[string]model.Tariff{}, statuses: map[string]datex.AFIRStatusUpdate{}}
			byCPO[id] = m
		}
		return m
	}

	// Fold in arrival order (so "latest wins" is truly the newest push).
	for _, doc := range docs {
		if doc == nil || doc.Kind == "" {
			continue
		}
		m := get(mobilithekCPOID(doc.Creator))
		if doc.Operator != "" {
			m.operator = doc.Operator
		}
		if doc.Creator.NationalIdentifier != "" || doc.Creator.Country != "" {
			m.creator = doc.Creator
		}
		switch doc.Kind {
		case "table":
			for _, c := range doc.Connectors {
				m.conns[connKey(c)] = c
			}
			for k, v := range doc.Tariffs {
				m.tariffs[k] = v
			}
		case "status":
			for _, u := range doc.Statuses {
				m.statuses[u.EVSEUID] = u // newest push's state for this refill point wins
			}
		}
	}

	// Apply each CPO's merged result once, under its own lock.
	for cpoID, m := range byCPO {
		func() {
			defer e.mobLocks.lock(cpoID)()
			e.seedAndHeartbeat(ctx, cpoID, m.operator, m.creator)
			if len(m.conns) > 0 {
				conns := make([]model.Connector, 0, len(m.conns))
				for _, c := range m.conns {
					conns = append(conns, c)
				}
				rows, aerr := e.applyTable(ctx, cpoID, conns, m.tariffs)
				n += rows
				if aerr != nil {
					err = errors.Join(err, aerr)
					return
				}
			}
			if len(m.statuses) > 0 {
				updates := make([]datex.AFIRStatusUpdate, 0, len(m.statuses))
				for _, u := range m.statuses {
					updates = append(updates, u)
				}
				rows, aerr := e.applyStatuses(ctx, cpoID, updates)
				n += rows
				err = errors.Join(err, aerr)
			}
		}()
	}
	return n, err
}

// seedAndHeartbeat ensures the (push-only, disabled) cpo row exists with a
// readable name and records the push heartbeat. Caller holds the per-CPO lock.
func (e *Engine) seedAndHeartbeat(ctx context.Context, cpoID, operator string, creator datex.AFIRCreator) {
	// Prefer the readable operator name from a table push; don't let a status
	// push (no operator) downgrade an already-seeded name — fall back to the raw
	// NAP id only on a cold start.
	name := operator
	if name == "" {
		if cur, ok, _ := e.Store.GetCPO(ctx, cpoID); ok && cur.Name != "" {
			name = cur.Name
		} else if creator.NationalIdentifier != "" {
			name = creator.NationalIdentifier
		} else {
			name = cpoID
		}
	}
	if serr := e.Store.SeedCPO(ctx, store.CPO{
		ID: cpoID, Name: name, OCPIBaseURL: "push://" + cpoID,
		Country: creator.Country, SourceType: "mobilithek", Enabled: false,
	}); serr != nil {
		e.Log.Warn("mobilithek: seed cpo", "cpo", cpoID, "err", serr)
	}
	if berr := e.Store.BumpCPOPush(ctx, cpoID); berr != nil {
		e.Log.Warn("mobilithek: bump push heartbeat", "cpo", cpoID, "err", berr)
	}
}

// applyTable upserts a table snapshot's connectors + ad-hoc tariffs. Resilient:
// a bad row is logged and skipped. Caller holds the per-CPO lock. It stops and
// returns an error only when the database is unavailable (see store.Unavailable).
func (e *Engine) applyTable(ctx context.Context, cpoID string, conns []model.Connector, tariffs map[string]model.Tariff) (n int, err error) {
	var pricedSeen []string
	conns = e.dropImplausible(cpoID, "", conns)
	// A table names chargers its publisher still has, so a charger retired by
	// an earlier pulled table comes back. This runs first so the tariff below
	// reopens on an active charger.
	seenE, seenC := make([]string, len(conns)), make([]string, len(conns))
	for i, c := range conns {
		seenE[i], seenC[i] = c.EVSEUID, c.ConnectorID
	}
	if revived, rerr := e.Store.ReviveChargers(ctx, cpoID, seenE, seenC); rerr != nil {
		e.Log.Error("mobilithek revive", "cpo", cpoID, "err", rerr)
		if store.Unavailable(rerr) {
			return n, rerr
		}
	} else if revived > 0 {
		e.Log.Info("mobilithek revived", "cpo", cpoID, "chargers", revived)
	}
	for _, conn := range conns {
		conn.CPOID = cpoID
		id, uerr := e.upsertConnector(ctx, conn)
		if uerr != nil {
			e.Log.Error("mobilithek upsert connector", "cpo", cpoID, "evse", conn.EVSEUID, "err", uerr)
			if store.Unavailable(uerr) {
				return n, uerr
			}
			continue
		}
		if conn.TariffID != "" {
			if _, ok := tariffs[conn.TariffID]; ok {
				pricedSeen = append(pricedSeen, conn.EVSEUID)
			}
		}
		if ch, perr := e.processTariff(ctx, id, conn, tariffs); perr != nil {
			e.Log.Error("mobilithek process tariff", "cpo", cpoID, "evse", conn.EVSEUID, "err", perr)
			if store.Unavailable(perr) {
				return n, perr
			}
		} else if ch {
			n++
		}
	}
	if cerr := e.Store.ConfirmTariffsSeen(ctx, cpoID, pricedSeen); cerr != nil {
		e.Log.Error("mobilithek confirm tariffs", "cpo", cpoID, "err", cerr)
		if store.Unavailable(cerr) {
			return n, cerr
		}
	}
	return n, nil
}

// applyStatuses applies live availability (+ optional price) updates by refill-
// point id. Caller holds the per-CPO lock.
//
// It works set-wise: one query finds the chargers of every refill point in the
// batch, one statement writes all their statuses, one query reads their open
// rates and one statement confirms the prices that are still current. Only a
// price that actually changed (or was withdrawn) takes the per-charger path.
// Per-charger statements made a status push cost several round trips and
// commits per charge point, which is what bounded the spool drain.
func (e *Engine) applyStatuses(ctx context.Context, cpoID string, updates []datex.AFIRStatusUpdate) (n int, err error) {
	if len(updates) == 0 {
		return 0, nil
	}
	uids := make([]string, 0, len(updates))
	for _, u := range updates {
		uids = append(uids, u.EVSEUID)
	}
	byEVSE, err := e.Store.ChargersForEVSEs(ctx, cpoID, uids)
	if err != nil {
		e.Log.Error("mobilithek chargers-for-evses", "cpo", cpoID, "evses", len(uids), "err", err)
		return 0, unavailableOnly(err)
	}

	type priced struct {
		row datex.AFIRStatusUpdate
		ch  store.EVSEConnector
	}
	var (
		writes    []store.StatusWrite
		withPrice []priced
		priceIDs  []int64
	)
	for _, u := range updates {
		avail := 0
		if u.Status == "AVAILABLE" {
			avail = 1
		}
		for _, row := range byEVSE[u.EVSEUID] {
			writes = append(writes, store.StatusWrite{ChargerID: row.ID, Status: u.Status, AvailableCount: avail})
			if u.Tariff == nil && u.PriceWithdrawn {
				// The publisher DID send a price for this point, and it prices
				// nothing (a €0 flat fee where no tariff has been filed). That is
				// evidence, not silence, so close any version we hold open —
				// otherwise the charger keeps ranking on a €0 session forever.
				if closed, cerr := e.Store.CloseCurrentTariff(ctx, row.ID); cerr != nil {
					e.Log.Error("mobilithek close withdrawn price", "id", row.ID, "err", cerr)
					if store.Unavailable(cerr) {
						return n, cerr
					}
				} else if closed {
					e.Log.Info("mobilithek price withdrawn", "cpo", cpoID, "evse", u.EVSEUID)
				}
			}
			if u.Tariff != nil && u.Tariff.OCPIID != "" {
				withPrice = append(withPrice, priced{row: u, ch: row})
				priceIDs = append(priceIDs, row.ID)
			}
		}
	}
	if err := e.Store.UpsertStatuses(ctx, writes); err != nil {
		e.Log.Error("mobilithek upsert statuses", "cpo", cpoID, "n", len(writes), "err", err)
		return 0, unavailableOnly(err)
	}
	n = len(writes)

	if len(withPrice) == 0 {
		return n, nil
	}
	current, err := e.Store.CurrentTariffRates(ctx, priceIDs)
	if err != nil {
		e.Log.Error("mobilithek current tariff rates", "cpo", cpoID, "err", err)
		return n, unavailableOnly(err)
	}
	confirm := make([]int64, 0, len(withPrice))
	for _, p := range withPrice {
		conn := model.Connector{
			CPOID: cpoID, EVSEUID: p.row.EVSEUID, ConnectorID: p.ch.ConnectorID,
			PowerKW: p.ch.PowerKW, CurrentType: p.ch.CurrentType, TariffID: p.row.Tariff.OCPIID,
		}
		cur, found := current[p.ch.ID]
		if _, perr := e.processStatusTariffFrom(ctx, p.ch.ID, conn, *p.row.Tariff, cur, found); perr != nil {
			e.Log.Error("mobilithek status tariff", "id", p.ch.ID, "err", perr)
			if store.Unavailable(perr) {
				return n, perr
			}
			continue
		}
		confirm = append(confirm, p.ch.ID)
	}
	if cerr := e.Store.ConfirmTariffs(ctx, confirm); cerr != nil {
		e.Log.Error("mobilithek confirm tariffs", "cpo", cpoID, "n", len(confirm), "err", cerr)
		return n, unavailableOnly(cerr)
	}
	return n, nil
}

// unavailableOnly keeps err only when it says the database was unavailable; any
// other error concerns the data itself, and applying it again would not help.
func unavailableOnly(err error) error {
	if store.Unavailable(err) {
		return err
	}
	return nil
}

// mobilithekCPOID derives a stable cpo id from the NAP creator id, e.g.
// "DE-NAP-GPJOULECONNECT" → "mob-gpjouleconnect".
func mobilithekCPOID(c datex.AFIRCreator) string {
	id := strings.ToLower(c.NationalIdentifier)
	id = strings.TrimPrefix(id, c.Country+"-")
	id = strings.TrimPrefix(id, strings.ToLower(c.Country)+"-")
	id = strings.TrimPrefix(id, "nap-")
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	slug := b.String()
	if slug == "" {
		return "mobilithek"
	}
	return "mob-" + slug
}
