package ingest

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/pricing"
	"github.com/appmire/charging/internal/store"
)

// repriceEvery is how often the stored euro figures of open tariffs are derived
// again.
const repriceEvery = 24 * time.Hour

// runReprice keeps the derived euro figures of open tariff versions current. They
// are computed when a version opens, but also depend on things that change while
// the published tariff does not: the date (a tariff element with a start or end
// date), the exchange rate, and our own price calculation.
func (s *Scheduler) runReprice(ctx context.Context) {
	for {
		start := time.Now()
		seen, changed, err := s.eng.RepriceOpen(ctx)
		if err != nil {
			s.log.Error("reprice open tariffs", "seen", seen, "changed", changed, "err", err)
		} else {
			s.log.Info("repriced open tariffs", "seen", seen, "changed", changed, "dur", time.Since(start))
		}
		// Right after, so the check sees the tariffs as just reviewed.
		start = time.Now()
		if total, added, err := s.eng.Store.RecordAnomalies(ctx); err != nil {
			s.log.Error("data check", "err", err)
		} else {
			s.log.Info("data check", "problems", total, "new", added, "dur", time.Since(start))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(repriceEvery):
		}
	}
}

// repriceBatch is how many open versions RepriceOpen reads and writes at a time.
const repriceBatch = 5000

// RepriceOpen derives the euro figures of every open tariff version again and
// stores those that differ, after checking the tariff for publishing errors. It opens no new versions: the published tariff is the
// same. A tariff whose currency can't be converted right now is left alone.
func (e *Engine) RepriceOpen(ctx context.Context) (seen, changed int, err error) {
	var after int64
	for {
		batch, err := e.Store.OpenTariffs(ctx, after, repriceBatch)
		if err != nil {
			return seen, changed, err
		}
		if len(batch) == 0 {
			return seen, changed, nil
		}
		var writes []store.DerivedPrices
		var contents []store.TariffContent
		for _, o := range batch {
			after = o.ChargerID
			seen++
			var tar model.Tariff
			if json.Unmarshal(o.Components, &tar) != nil {
				continue
			}
			// The checks for publishing errors apply to what is already stored too.
			if checked := pricing.Check(o.CPOID, tar); checked.Issue != tar.Issue || checked.Hash() != tar.Hash() {
				tar = checked
				js, err := tar.Components()
				if err != nil {
					return seen, changed, err
				}
				contents = append(contents, store.TariffContent{VersionID: o.VersionID, OldHash: o.Hash, Hash: tar.Hash(), Components: js})
			}
			if _, ok := e.toEUR(ctx, 1, tar.Currency); !ok {
				continue
			}
			comparable, prices := e.euroPrices(ctx, tar, model.Connector{PowerKW: o.PowerKW, CurrentType: o.CurrentType})
			if samePrices(o.Comparable, comparable, o.Prices, prices) {
				continue
			}
			if prices == nil {
				prices = map[string]float64{}
			}
			js, err := json.Marshal(prices)
			if err != nil {
				return seen, changed, err
			}
			writes = append(writes, store.DerivedPrices{VersionID: o.VersionID, Comparable: comparable, Prices: js})
		}
		if err := e.Store.UpdateTariffContents(ctx, contents); err != nil {
			return seen, changed, err
		}
		if err := e.Store.UpdateDerivedPrices(ctx, writes); err != nil {
			return seen, changed, err
		}
		changed += len(writes)
	}
}

// samePrices compares stored with newly derived figures, to a tenth of a cent.
func samePrices(oldC, newC *float64, oldP, newP map[string]float64) bool {
	const eps = 1e-3
	if (oldC == nil) != (newC == nil) || (oldC != nil && math.Abs(*oldC-*newC) > eps) {
		return false
	}
	if len(oldP) != len(newP) {
		return false
	}
	for k, v := range newP {
		if o, ok := oldP[k]; !ok || math.Abs(o-v) > eps {
			return false
		}
	}
	return true
}

// supersededEvery bounds how long a charger published by both a register and a
// richer source can show twice, or a register entry stay hidden after the richer
// one is gone.
const supersededEvery = 15 * time.Minute

// runSuperseded keeps the duplicate flags that the public search filters on
// current. The export refreshes them too, right before a full dump.
func (s *Scheduler) runSuperseded(ctx context.Context) {
	for {
		if _, err := s.eng.Store.RecomputeSuperseded(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("recompute superseded chargers", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(supersededEvery):
		}
	}
}
