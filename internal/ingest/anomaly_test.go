package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/ocpi"
	"github.com/appmire/charging/internal/store"
)

func energyFee(energy, hourly float64) model.Tariff {
	pcs := []model.PriceComponent{{Type: "ENERGY", Price: energy}}
	if hourly > 0 {
		pcs = append(pcs, model.PriceComponent{Type: "TIME", Price: hourly})
	}
	return model.Tariff{OCPIID: "t", Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: pcs}}}
}

// A charger that keeps alternating between two tariffs settles on the dearer one;
// a third tariff still counts as a change.
func TestFlappingTariffSettles(t *testing.T) {
	st, eng, feed, src := mockSource(t)
	ctx := context.Background()
	feed.set([]ocpi.Location{sampleLocation("AVAILABLE")}, []ocpi.Tariff{sampleTariff(0.45, time.Now())})
	must(t, eng.RunPrices(ctx, src))
	id := singleChargerID(t, st)
	if _, err := st.Pool.Exec(ctx, `DELETE FROM tariff_version`); err != nil {
		t.Fatal(err)
	}
	conn := model.Connector{CPOID: "mockcpo", PowerKW: 11, CurrentType: "AC", TariffID: "t"}
	put := func(tar model.Tariff) bool {
		t.Helper()
		ch, err := eng.processTariff(ctx, id, conn, map[string]model.Tariff{"t": tar})
		must(t, err)
		return ch
	}
	low, high := energyFee(0.40, 0), energyFee(0.60, 0)
	for range 40 {
		put(low)
		put(high)
	}
	total, open := versionCounts(t, ctx, eng, id)
	if open != 1 || total != 20 {
		t.Fatalf("versions = %d (open %d); want 20 and 1", total, open)
	}
	if p := *currentPrice(t, st, id); p < 27 {
		t.Errorf("held price %v is the lower one", p)
	}
	if !put(energyFee(0.30, 0)) {
		t.Error("a third tariff was held back")
	}
}

// Stored tariffs are checked in place: no new version, and the figures follow.
func TestRepriceOpen_ChecksStoredTariffs(t *testing.T) {
	st, eng, feed, src := mockSource(t)
	ctx := context.Background()
	feed.set([]ocpi.Location{sampleLocation("AVAILABLE")}, []ocpi.Tariff{sampleTariff(0.45, time.Now())})
	must(t, eng.RunPrices(ctx, src))
	id := singleChargerID(t, st)
	store1 := func(tar model.Tariff) {
		t.Helper()
		js, err := tar.Components()
		must(t, err)
		_, err = st.Pool.Exec(ctx, `UPDATE tariff_version SET tariff_hash=$1, price_components=$2, comparable_price_eur=99`, tar.Hash(), js)
		must(t, err)
	}

	store1(energyFee(0.50, 30))
	_, _, err := eng.RepriceOpen(ctx)
	must(t, err)
	hash, _, err := st.CurrentTariffHash(ctx, id)
	must(t, err)
	if hash != energyFee(0.50, 0).Hash() || *currentPrice(t, st, id) > 30 {
		t.Errorf("copied fee still counts: price %v", *currentPrice(t, st, id))
	}

	store1(energyFee(0.0059, 0))
	_, _, err = eng.RepriceOpen(ctx)
	must(t, err)
	if p := currentPrice(t, st, id); p != nil {
		t.Errorf("implausible kWh price still gives %v", *p)
	}
	assertCounts(t, st, 1, 1, 1)

	// The daily check: known at the first run, so not new; gone once fixed.
	total, added, err := st.RecordAnomalies(ctx)
	must(t, err)
	if total != 1 || added != 0 {
		t.Fatalf("first check: total %d new %d; want 1 and 0", total, added)
	}
	_, err = st.Pool.Exec(ctx, `UPDATE tariff_version SET price_components = price_components - 'issue', comparable_price_eur = 150`)
	must(t, err)
	if total, added, err = st.RecordAnomalies(ctx); err != nil || total != 1 || added != 1 {
		t.Fatalf("second check: total %d new %d err %v; want 1 and 1", total, added, err)
	}
	r, err := st.Anomalies(ctx)
	must(t, err)
	if len(r.Kinds) != 1 || r.Kinds[0] != (store.AnomalyKind{Kind: "session_over_100", Total: 1, New: 1}) || len(r.Groups) != 1 {
		t.Errorf("report = %+v", r)
	}
}
