package store

import (
	"testing"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/testdb"
)

// TestChargersToRefreshSkipsRetired: a charger the listing no longer carries is
// retired, and the status crawl must stop polling it (Monta answers 404 for the
// ids it renumbered).
func TestChargersToRefreshSkipsRetired(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SeedCPO(ctx, CPO{ID: "refresh-test", Name: "Refresh test", OCPIBaseURL: "https://example.invalid", SourceType: "monta"}); err != nil {
		t.Fatal(err)
	}
	resetCPO(t, s, "refresh-test")
	for _, evse := range []string{"BE*MON*E1", "BE*MON*E2"} {
		if _, err := s.UpsertCharger(ctx, model.Connector{CPOID: "refresh-test", EVSEUID: evse, ConnectorID: "1", Lat: 51.05, Lon: 3.72}); err != nil {
			t.Fatal(err)
		}
	}
	if retired, _, err := s.RetireAbsentChargers(ctx, "refresh-test", []string{"BE*MON*E2"}, []string{"1"}); err != nil || retired != 1 {
		t.Fatalf("retired=%d err=%v, want 1", retired, err)
	}
	got, err := s.ChargersToRefresh(ctx, "refresh-test", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].EVSEUID != "BE*MON*E2" {
		t.Fatalf("refresh targets = %+v, want only BE*MON*E2", got)
	}
}

// TestRetireClosesOpenPrice: a retired charger stops counting as a current
// price, and the closed version is kept as history.
func TestRetireClosesOpenPrice(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SeedCPO(ctx, CPO{ID: "retire-price", Name: "Retire price", OCPIBaseURL: "https://example.invalid", SourceType: "ocpi"}); err != nil {
		t.Fatal(err)
	}
	resetCPO(t, s, "retire-price")
	id, err := s.UpsertCharger(ctx, model.Connector{CPOID: "retire-price", EVSEUID: "BE*TST*E9", ConnectorID: "1", Lat: 51.05, Lon: 3.72})
	if err != nil {
		t.Fatal(err)
	}
	tr := model.Tariff{Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: []model.PriceComponent{{Type: "ENERGY", Price: 0.5, StepSize: 1}}}}}
	comp, _ := tr.Components()
	price := 20.0
	if err := s.ReplaceTariff(ctx, id, TariffWrite{Hash: tr.Hash(), Components: comp, Comparable: &price, Currency: "EUR"}); err != nil {
		t.Fatal(err)
	}
	if retired, _, err := s.RetireAbsentChargers(ctx, "retire-price", []string{"other"}, []string{"1"}); err != nil || retired != 1 {
		t.Fatalf("retired=%d err=%v, want 1", retired, err)
	}
	if _, found, err := s.CurrentTariffHash(ctx, id); err != nil || found {
		t.Fatalf("retired charger still has an open price (found=%v err=%v)", found, err)
	}
	if n := countVersions(t, s, id); n != 1 {
		t.Fatalf("%d versions, want the closed one kept", n)
	}
}

// resetCPO removes a test source's chargers and their history, so a DB test can
// run again (go test -count=N) against the same database.
func resetCPO(t *testing.T, s *Store, cpoID string) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM tariff_version WHERE charger_id IN (SELECT id FROM charger WHERE cpo_id=$1)`,
		`DELETE FROM charger_status WHERE charger_id IN (SELECT id FROM charger WHERE cpo_id=$1)`,
		`DELETE FROM charger WHERE cpo_id=$1`,
	} {
		if _, err := s.Pool.Exec(t.Context(), q, cpoID); err != nil {
			t.Fatal(err)
		}
	}
}

// TestEVSELookupsSkipRetired: a push naming a retired charger finds nothing.
func TestEVSELookupsSkipRetired(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SeedCPO(ctx, CPO{ID: "push-retired", Name: "Push retired", OCPIBaseURL: "https://example.invalid", SourceType: "mobilithek"}); err != nil {
		t.Fatal(err)
	}
	resetCPO(t, s, "push-retired")
	if _, err := s.UpsertCharger(ctx, model.Connector{CPOID: "push-retired", EVSEUID: "DE*UFC*E1", ConnectorID: "1", Lat: 51.05, Lon: 3.72}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE charger SET retired = true, retired_at = now() WHERE cpo_id = 'push-retired'`); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ChargersForEVSE(ctx, "push-retired", "DE*UFC*E1"); err != nil || len(got) != 0 {
		t.Fatalf("ChargersForEVSE = %v, %v; want none", got, err)
	}
	if got, err := s.ChargersForEVSEAny(ctx, "DE*UFC*E1"); err != nil || len(got) != 0 {
		t.Fatalf("ChargersForEVSEAny = %v, %v; want none", got, err)
	}
}
