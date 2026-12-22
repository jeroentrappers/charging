package main

import (
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/appmire/charging/internal/fx"
	"github.com/appmire/charging/internal/pricing"
	"github.com/appmire/charging/internal/store"
)

func TestClientIP_IgnoresWhatTheClientSent(t *testing.T) {
	for _, c := range []struct{ xff, xreal, want string }{
		{"6.6.6.6, 203.0.113.9", "203.0.113.9", "203.0.113.9"},
		{"6.6.6.6, 203.0.113.9", "", "203.0.113.9"},
		{"203.0.113.9", "", "203.0.113.9"},
		{"", "", "unknown"},
	} {
		if got := clientIP(c.xff, c.xreal); got != c.want {
			t.Errorf("clientIP(%q, %q) = %q, want %q", c.xff, c.xreal, got, c.want)
		}
	}
}

func TestIPLimiter_PruneKeepsBusyClients(t *testing.T) {
	l := newIPLimiter(time.Hour, 1)
	l.allow("busy")
	l.m["idle"] = newIPLimiter(time.Hour, 1).get("idle")
	l.pruneLocked()
	if l.m["busy"] == nil || l.m["idle"] != nil {
		t.Errorf("after prune: %v", l.m)
	}
}

// Prices recomputed at request time are euros, like the stored ones.
func TestRepriceNow_ConvertsToEuro(t *testing.T) {
	ecb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`<Envelope><Cube><Cube time="` + time.Now().Format("2006-01-02") + `"><Cube currency="PLN" rate="4.0"/></Cube></Cube></Envelope>`))
	}))
	defer ecb.Close()
	s := &server{fx: &fx.Cache{URL: ecb.URL}}
	tariff := func(cur string) []byte {
		return []byte(`{"currency":"` + cur + `","elements":[{"price_components":[{"type":"ENERGY","price":2.4,"step_size":1}]}]}`)
	}
	price := func(cur string, stored float64) store.NearbyCharger {
		c := store.NearbyCharger{PowerKW: 11, CurrentType: "AC", Components: tariff(cur), PriceEUR: &stored}
		s.repriceNow(t.Context(), &c, priceSpec{custom: &pricing.CustomSession{BatteryKWh: 40}}, pricing.DefaultVehicle, time.Now())
		return c
	}
	eur, pln, unknown := price("EUR", 1), price("PLN", 1), price("XXX", 7)
	if math.Abs(*pln.PriceEUR*4-*eur.PriceEUR) > 0.01 || math.Abs(*pln.SessionPrice*4-*eur.SessionPrice) > 0.01 {
		t.Errorf("PLN headline %v session %v; the same tariff in EUR gives %v and %v", *pln.PriceEUR, *pln.SessionPrice, *eur.PriceEUR, *eur.SessionPrice)
	}
	if *unknown.PriceEUR != 7 || unknown.SessionPrice != nil {
		t.Errorf("an unconvertible tariff must keep its stored headline, got %v / %v", *unknown.PriceEUR, unknown.SessionPrice)
	}
}
