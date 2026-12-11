package store

import (
	"testing"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/testdb"
)

func TestPlanRehashMergesContiguousDuplicates(t *testing.T) {
	d := func(day int) time.Time { return time.Date(2026, 12, day, 4, 0, 0, 0, time.UTC) }
	p := func(t time.Time) *time.Time { return &t }
	// One charger flipping between two orderings of the same tariff (A/B), then a
	// real change (C), then a withdrawal gap, then C again.
	vs := []RehashVersion{
		{ID: 1, ChargerID: 7, Hash: "a", NewHash: "x", ObservedFrom: d(1), ObservedTo: p(d(2)), LastConfirmedAt: d(2)},
		{ID: 2, ChargerID: 7, Hash: "b", NewHash: "x", ObservedFrom: d(2), ObservedTo: p(d(3)), LastConfirmedAt: d(3)},
		{ID: 3, ChargerID: 7, Hash: "a", NewHash: "x", ObservedFrom: d(3), ObservedTo: p(d(4)), LastConfirmedAt: d(4)},
		{ID: 4, ChargerID: 7, Hash: "c", NewHash: "c", ObservedFrom: d(4), ObservedTo: p(d(5)), LastConfirmedAt: d(5)},
		{ID: 5, ChargerID: 7, Hash: "c", NewHash: "c", ObservedFrom: d(6), ObservedTo: nil, LastConfirmedAt: d(9)},
		// Next charger: same hash as charger 7's last version, must not merge across.
		{ID: 6, ChargerID: 8, Hash: "c", NewHash: "c", ObservedFrom: d(5), ObservedTo: p(d(6)), LastConfirmedAt: d(6)},
		{ID: 7, ChargerID: 8, Hash: "d", NewHash: "c", ObservedFrom: d(6), ObservedTo: nil, LastConfirmedAt: d(9)},
	}
	plan := PlanRehash(vs)

	if got, want := plan.Delete, []int64{2, 3, 7}; !equalIDs(got, want) {
		t.Fatalf("delete = %v, want %v", got, want)
	}
	if e, ok := plan.Extend[1]; !ok || !e.To.Equal(d(4)) || !e.Confirmed.Equal(d(4)) {
		t.Fatalf("version 1 should absorb 2 and 3 up to day 4, got %+v", plan.Extend[1])
	}
	if e, ok := plan.Extend[6]; !ok || e.To != nil || !e.Confirmed.Equal(d(9)) {
		t.Fatalf("version 6 should absorb the open version 7, got %+v", plan.Extend[6])
	}
	if _, ok := plan.Extend[4]; ok {
		t.Fatal("version 4 must not absorb version 5 across the withdrawal gap")
	}
	if plan.Rehash[1] != "x" || len(plan.Rehash) != 1 {
		t.Fatalf("only version 1 needs a new hash, got %v", plan.Rehash)
	}
}

func TestLegacyHashMatchesOldBehaviour(t *testing.T) {
	// Already-sorted components hash the same under both algorithms; that keeps
	// the round-trip check meaningful for rows the bug never touched.
	tr := model.Tariff{Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: []model.PriceComponent{
		{Type: "ENERGY", Price: 0.5, StepSize: 1}, {Type: "FLAT", Price: 1},
	}}}}
	if legacyTariffHash(tr) == "" {
		t.Fatal("empty hash")
	}
	swapped := tr
	swapped.Elements = []model.TariffElement{{PriceComponents: []model.PriceComponent{
		{Type: "FLAT", Price: 1}, {Type: "ENERGY", Price: 0.5, StepSize: 1},
	}}}
	if legacyTariffHash(tr) == legacyTariffHash(swapped) {
		t.Fatal("legacy hash should still see component order (that was the bug)")
	}
	if tr.Hash() != swapped.Hash() {
		t.Fatal("new hash should not")
	}
}

func equalIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestRehashTariffs_DB runs the rehash against a real database: the A/B/A flip
// of one tariff written by the old hash collapses into one version that stays
// open, and a later ingest of the same tariff finds its hash unchanged.
func TestRehashTariffs_DB(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SeedCPO(ctx, CPO{ID: "rehash-test", Name: "Rehash test", OCPIBaseURL: "https://example.invalid", SourceType: "ocpi"}); err != nil {
		t.Fatal(err)
	}
	resetCPO(t, s, "rehash-test")
	id, err := s.UpsertCharger(ctx, model.Connector{CPOID: "rehash-test", EVSEUID: "BE*TST*E1", ConnectorID: "1", Lat: 51.05, Lon: 3.72})
	if err != nil {
		t.Fatal(err)
	}
	energyFirst := model.Tariff{Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: []model.PriceComponent{
		{Type: "ENERGY", Price: 0.5082, StepSize: 1}, {Type: "PARKING_TIME", Price: 0, StepSize: 60},
	}}}}
	parkingFirst := model.Tariff{Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: []model.PriceComponent{
		{Type: "PARKING_TIME", Price: 0, StepSize: 60}, {Type: "ENERGY", Price: 0.5082, StepSize: 1},
	}}}}
	// Write the flip the way the old code did: each ordering under its legacy hash.
	for _, tr := range []model.Tariff{energyFirst, parkingFirst, energyFirst} {
		comp, _ := tr.Components()
		price := 23.98
		if err := s.ReplaceTariff(ctx, id, TariffWrite{Hash: legacyTariffHash(tr), Components: comp, Comparable: &price, Currency: "EUR"}); err != nil {
			t.Fatal(err)
		}
	}

	dry, err := s.RehashTariffs(ctx, 1000, true, nil)
	if err != nil || dry.Merged != 2 {
		t.Fatalf("dry run: merged=%d err=%v, want 2 merges", dry.Merged, err)
	}
	if n := countVersions(t, s, id); n != 3 {
		t.Fatalf("dry run wrote: %d versions left, want 3", n)
	}

	st, err := s.RehashTariffs(ctx, 1000, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Merged != 2 || st.LegacyMismatch != 0 {
		t.Fatalf("stats = %+v, want 2 merged and no legacy mismatch", st)
	}
	if n := countVersions(t, s, id); n != 1 {
		t.Fatalf("%d versions left, want 1", n)
	}
	cur, found, err := s.CurrentTariffHash(ctx, id)
	if err != nil || !found {
		t.Fatalf("no open version after rehash (found=%v err=%v)", found, err)
	}
	if cur != parkingFirst.Hash() || cur != energyFirst.Hash() {
		t.Fatal("open version does not carry the order-independent hash")
	}

	// A second run finds nothing to do and does not mistake the new hashes for
	// rows it cannot account for.
	again, err := s.RehashTariffs(ctx, 1000, false, nil)
	if err != nil || again.Merged != 0 || again.Rehashed != 0 || again.LegacyMismatch != 0 {
		t.Fatalf("second run: %+v err=%v, want a no-op", again, err)
	}
}

func countVersions(t *testing.T, s *Store, chargerID int64) int {
	t.Helper()
	var n int
	if err := s.Pool.QueryRow(t.Context(), `SELECT count(*) FROM tariff_version WHERE charger_id=$1`, chargerID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
