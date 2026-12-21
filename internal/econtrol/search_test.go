package econtrol

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync/atomic"
	"testing"
)

// fakeSearch answers like the live API: the searchCap stations nearest to the
// query point, whatever radius is asked for.
func fakeSearch(t *testing.T, stations []map[string]any, calls *int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt64(calls, 1)
		lat, _ := strconv.ParseFloat(r.URL.Query().Get("latitude"), 64)
		lon, _ := strconv.ParseFloat(r.URL.Query().Get("longitude"), 64)
		type hit struct {
			d  float64
			st map[string]any
		}
		hits := make([]hit, 0, len(stations))
		for _, st := range stations {
			loc := st["location"].(map[string]any)
			hits = append(hits, hit{haversineKm(lat, lon, loc["lat"].(float64), loc["lon"].(float64)), st})
		}
		sort.Slice(hits, func(i, j int) bool { return hits[i].d < hits[j].d })
		if len(hits) > searchCap {
			hits = hits[:searchCap]
		}
		out := make([]map[string]any, 0, len(hits))
		for _, h := range hits {
			st := map[string]any{}
			for k, v := range h.st {
				st[k] = v
			}
			st["distance"] = h.d
			out = append(out, st)
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
}

func TestSearchPoints_TilesPastTheCap(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	var stations []map[string]any
	add := func(country string, lat, lon float64, status string) {
		i := len(stations)
		stations = append(stations, map[string]any{
			"countryId": country, "operatorId": fmt.Sprintf("OP%d", i%7), "stationId": fmt.Sprintf("S%d", i),
			"stationStatus": status, "label": "x", "location": map[string]any{"lat": lat, "lon": lon},
			"points": []map[string]any{{
				"evseId": fmt.Sprintf("AT*X*E%d", i), "status": "AVAILABLE", "capacityKw": 22.0,
				// /search sends enum lists as objects, not the walk's strings.
				"connectorType":   []map[string]any{{"key": "CTYPE2", "description": "IEC62196-2 Type 2", "legacy": true, "consumerName": "TYPE_2_AC"}},
				"electricityType": []string{"AC_3_PHASE"},
				"priceCentKwh":    50.0, "location": map[string]any{"lat": lat, "lon": lon},
			}},
		})
	}
	for i := 0; i < 1500; i++ { // spread over the country
		add("AT", 46.4+rng.Float64()*2.6, 9.6+rng.Float64()*7.5, "ACTIVE")
	}
	for i := 0; i < 600; i++ { // a dense city, far over the cap per search
		add("AT", 48.20+rng.Float64()*0.05, 16.35+rng.Float64()*0.05, "ACTIVE")
	}
	add("AT", 47.0, 13.0, "INACTIVE")
	add("DE", 48.9, 12.0, "ACTIVE") // a neighbour's station near the border

	var calls int64
	srv := fakeSearch(t, stations, &calls)
	defer srv.Close()
	c := New(srv.URL, "k")
	conns, tariffs, err := c.SearchPoints(context.Background(), "at-econtrol", "AT")
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 2100 {
		t.Fatalf("got %d connectors, want every active Austrian point (2100)", len(conns))
	}
	if len(tariffs) != 2100 {
		t.Fatalf("got %d tariffs, want 2100", len(tariffs))
	}
	seen := map[string]bool{}
	for _, cn := range conns {
		if seen[cn.EVSEUID] {
			t.Fatalf("duplicate %s", cn.EVSEUID)
		}
		seen[cn.EVSEUID] = true
		if cn.Lat == 0 || cn.EVSEStatus != "AVAILABLE" || cn.PlugType != "IEC_62196_T2" {
			t.Fatalf("bad mapping: %+v", cn)
		}
	}
	first := atomic.LoadInt64(&calls)

	// The next pass starts from the cached leaves: no re-splitting.
	atomic.StoreInt64(&calls, 0)
	if conns, _, err = c.SearchPoints(context.Background(), "at-econtrol", "AT"); err != nil || len(conns) != 2100 {
		t.Fatalf("second pass: %d, %v", len(conns), err)
	}
	if second := atomic.LoadInt64(&calls); second >= first {
		t.Fatalf("second pass made %d calls, first %d: the leaves were not reused", second, first)
	}
}

func TestSearchPoints_FailedCellFailsThePass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	if _, _, err := New(srv.URL, "k").SearchPoints(context.Background(), "at-econtrol", "AT"); err == nil {
		t.Fatal("want an error when cells cannot be read")
	}
}
