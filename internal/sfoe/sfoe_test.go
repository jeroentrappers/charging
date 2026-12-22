package sfoe

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI serves a tiny SFOE API: two locations, one net tariff, and a status
// stream the test appends to.
type fakeAPI struct {
	mu        sync.Mutex
	status    []string // JSON status records, in arrival order
	dateFroms []string
	locHits   int
}

const fakeLocations = `[
 {"country_code":"CH","party_id":"360","id":"L1","name":"Bahnhof","address":"Bahnhofplatz 1","city":"Bern","postal_code":"3011","country":"CHE",
  "coordinates":{"latitude":"46.948090","longitude":"7.447440"},
  "evses":[{"uid":"142237","evse_id":"CH*360*E254605","status":"AVAILABLE",
            "connectors":[{"id":"145120","standard":"IEC_62196_T2_COMBO","format":"CABLE","power_type":"DC","max_voltage":800,"max_amperage":250,"max_electric_power":150000,"tariff_ids":["T1"]}]}]},
 {"country_code":"CH","party_id":"MIG","id":"L2","name":"Garage","address":"Weg 2","city":"Zug","postal_code":"6300","country":"CHE",
  "coordinates":{"latitude":"47.170000","longitude":"8.510000"},
  "evses":[{"uid":"9eea1e84","status":"AVAILABLE",
            "connectors":[{"id":"1","standard":"IEC_62196_T2","format":"SOCKET","power_type":"AC_3_PHASE","max_voltage":400,"max_amperage":32,"max_electric_power":22000,"tariff_ids":["T1"]}]}]}
]`

const fakeTariffs = `[{"country_code":"CH","party_id":"360","id":"T1","currency":"CHF","tax_included":"NO",
 "elements":[{"price_components":[{"type":"ENERGY","price":0.5,"vat":8.1,"step_size":1}]}]}]`

func (a *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(r.URL.Path, "/locations"):
		a.locHits++
		w.Header().Set("X-Total-Count", "2")
		fmt.Fprintf(w, `{"status_code":1000,"data":%s}`, fakeLocations)
	case strings.HasSuffix(r.URL.Path, "/tariffs"):
		w.Header().Set("X-Total-Count", "1")
		fmt.Fprintf(w, `{"status_code":1000,"data":%s}`, fakeTariffs)
	case strings.HasSuffix(r.URL.Path, "/status"):
		a.dateFroms = append(a.dateFroms, r.URL.Query().Get("date_from"))
		fmt.Fprintf(w, `{"status_code":1000,"data":[%s]}`, strings.Join(a.status, ","))
	default:
		http.NotFound(w, r)
	}
}

func statusRecJSON(party, uid, status, at string) string {
	return fmt.Sprintf(`{"country_code":"CH","party_id":%q,"location_id":"x","evse_uid":%q,"status":%q,"last_updated":%q}`, party, uid, status, at)
}

func TestFeed(t *testing.T) {
	ctx := context.Background()
	api := &fakeAPI{status: []string{
		statusRecJSON("360", "142237", "AVAILABLE", "2026-12-21T10:00:00Z"),
		statusRecJSON("360", "142237", "CHARGING", "2026-12-21T10:05:00Z"),
	}}
	srv := httptest.NewServer(api)
	defer srv.Close()
	f := New(srv.URL+"/ocpi", srv.Client())

	conns, err := f.Availability(ctx, "ch-sfoe")
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]string{}
	for _, c := range conns {
		by[c.EVSEUID] = c.EVSEStatus
	}
	// Keyed by the eMI3 evse_id where there is one, else the uid; status from
	// the status stream (latest wins), UNKNOWN when never reported.
	if by["CH*360*E254605"] != "CHARGING" {
		t.Errorf("CH*360*E254605 = %q; want CHARGING (latest status record)", by["CH*360*E254605"])
	}
	if s, ok := by["9eea1e84"]; !ok || s != "UNKNOWN" {
		t.Errorf("unreported EVSE = %q (present=%v); want UNKNOWN, not the stale master-data status", s, ok)
	}
	bootstrapFrom := bootstrapFrom.Format(time.RFC3339)
	if api.dateFroms[0] != bootstrapFrom {
		t.Errorf("cold start date_from = %q; want %q", api.dateFroms[0], bootstrapFrom)
	}

	// Next pass: only new arrivals are asked for, and locations come from cache.
	api.mu.Lock()
	api.status = []string{statusRecJSON("MIG", "9eea1e84", "AVAILABLE", "2026-12-21T10:06:00Z")}
	api.mu.Unlock()
	conns, err = f.Availability(ctx, "ch-sfoe")
	if err != nil {
		t.Fatal(err)
	}
	by = map[string]string{}
	for _, c := range conns {
		by[c.EVSEUID] = c.EVSEStatus
	}
	if by["9eea1e84"] != "AVAILABLE" || by["CH*360*E254605"] != "CHARGING" {
		t.Errorf("after delta = %v; want MIG available, 360 still charging", by)
	}
	if last := api.dateFroms[len(api.dateFroms)-1]; last == bootstrapFrom {
		t.Errorf("second pass re-walked from the beginning")
	}
	if api.locHits != 1 {
		t.Errorf("locations fetched %d times; want 1 (cached)", api.locHits)
	}

	// Full: fresh locations and tariffs, with VAT added to the net price.
	conns, tars, err := f.Full(ctx, "ch-sfoe")
	if err != nil {
		t.Fatal(err)
	}
	if api.locHits != 2 {
		t.Errorf("Full did not refresh locations (hits=%d)", api.locHits)
	}
	tar, ok := tars["T1"]
	if !ok || len(tar.Elements) == 0 || len(tar.Elements[0].PriceComponents) == 0 {
		t.Fatalf("tariff T1 missing: %+v", tars)
	}
	if got := tar.Elements[0].PriceComponents[0].Price; math.Abs(got-0.5405) > 1e-9 {
		t.Errorf("gross energy price = %v; want 0.5405 (0.50 + 8.1%% VAT)", got)
	}
	var dc bool
	for _, c := range conns {
		if c.EVSEUID == "CH*360*E254605" {
			dc = c.TariffID == "T1" && c.PowerKW == 150
		}
	}
	if !dc {
		t.Errorf("DC connector lost its tariff or power: %+v", conns)
	}
}

func TestFeed_EmptyLocationsIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "0")
		fmt.Fprint(w, `{"status_code":1000,"data":[]}`)
	}))
	defer srv.Close()
	if _, err := New(srv.URL, srv.Client()).Availability(context.Background(), "ch-sfoe"); err == nil {
		t.Fatal("an empty locations response must fail the pass, not report zero chargers")
	}
}
