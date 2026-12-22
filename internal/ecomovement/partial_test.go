package ecomovement

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func sitePage(id, refillPoints, lat string) string {
	return `{"aegiEnergyInfrastructureTablePublication":{"energyInfrastructureTable":[{"energyInfrastructureSite":[{
		"locationReference":{"locPointLocation":{"coordinatesForDisplay":{"latitude":` + lat + `,"longitude":4}}},
		"energyInfrastructureStation":[{"numberOfRefillPoints":` + refillPoints + `,"refillPoint":[{"aegiElectricChargingPoint":
		{"idG":"` + id + `","connector":[{"maxPowerAtSocket":11000}]}}]}]}]}]}}`
}

func fetchPages(t *testing.T, pages ...string) (int, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var offset int
		_, _ = fmt.Sscan(r.URL.Query().Get("offset"), &offset)
		if i := offset / pageSize; i < len(pages) {
			fmt.Fprint(w, pages[i])
			return
		}
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	conns, _, err := Fetch(context.Background(), "x", srv.URL, "")
	return len(conns), err
}

// A page that does not decode must fail the walk, not end it.
func TestFetch_MalformedPageIsAnError(t *testing.T) {
	if n, err := fetchPages(t, sitePage("a", "1", "51"), sitePage("b", `"1"`, "51"), sitePage("c", "1", "51")); err == nil {
		t.Fatalf("got %d connectors and no error", n)
	}
}

// Neither does a page whose sites are all unusable (no coordinates).
func TestFetch_PageWithoutUsableSitesIsNotTheEnd(t *testing.T) {
	if n, err := fetchPages(t, sitePage("a", "1", "51"), sitePage("b", "1", "0"), sitePage("c", "1", "51")); err != nil || n != 2 {
		t.Fatalf("got %d connectors, err = %v; want 2", n, err)
	}
}
