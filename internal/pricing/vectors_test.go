package pricing

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/appmire/charging/internal/model"
)

// The vectors are shared with the web client's evaluator, which must give the
// same prices.
func TestVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct {
			Name    string       `json:"name"`
			Tariff  model.Tariff `json:"tariff"`
			Session struct {
				KWh      float64 `json:"kwh"`
				Power    float64 `json:"power"`
				AvgPower float64 `json:"avg_power"`
				At       string  `json:"at"`
			} `json:"session"`
			Expected *float64 `json:"expected"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			at, err := time.Parse("2006-01-02T15:04:05", v.Session.At)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := Evaluate(v.Tariff, Session{KWh: v.Session.KWh, Power: v.Session.Power, AvgPower: v.Session.AvgPower, At: at})
			switch {
			case v.Expected == nil && ok:
				t.Errorf("got %v, want no price", got)
			case v.Expected != nil && (!ok || got != *v.Expected):
				t.Errorf("got %v (ok=%v), want %v", got, ok, *v.Expected)
			}
		})
	}
}

// Stored prices test dates on the current day, not on the reference date that
// fixes their time of day; the *At functions use the given moment.
func TestStoredPricesUseTheCurrentDate(t *testing.T) {
	old := today
	defer func() { today = old }()
	today = func() time.Time { return time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC) }

	el := func(price float64, r *model.Restrictions) model.TariffElement {
		return model.TariffElement{Restrictions: r, PriceComponents: []model.PriceComponent{{Type: "ENERGY", Price: price}}}
	}
	tar := model.Tariff{Elements: []model.TariffElement{
		el(0.10, &model.Restrictions{EndDate: "2025-02-01"}), // running at the 2024 reference date
		el(0.40, &model.Restrictions{StartDate: "2026-12-01"}),
		el(0.50, nil),
	}}
	plain := func(price float64) model.Tariff { return model.Tariff{Elements: []model.TariffElement{el(price, nil)}} }

	want, _ := Headline(plain(0.40), 11, "AC", DefaultVehicle)
	if got, _ := Headline(tar, 11, "AC", DefaultVehicle); got != want {
		t.Errorf("Headline = %v, want %v", got, want)
	}
	wantAll := AllPrices(plain(0.40), 11, "AC", DefaultVehicle)
	for k, got := range AllPrices(tar, 11, "AC", DefaultVehicle) {
		if got != wantAll[k] {
			t.Errorf("AllPrices[%s] = %v, want %v", k, got, wantAll[k])
		}
	}
	if got, _ := Comparable(tar, 11); got != 12 {
		t.Errorf("Comparable = %v, want 12", got)
	}
	at := time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC)
	want, _ = Headline(plain(0.10), 11, "AC", DefaultVehicle)
	if got, _ := HeadlineAt(tar, 11, "AC", DefaultVehicle, at); got != want {
		t.Errorf("HeadlineAt = %v, want %v", got, want)
	}
}
