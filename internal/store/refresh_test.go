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
