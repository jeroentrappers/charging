package model

import "testing"

func TestTariffHashIgnoresComponentOrder(t *testing.T) {
	// The same DOT-NL tariff as published on two consecutive days.
	a := Tariff{Currency: "EUR", Elements: []TariffElement{{PriceComponents: []PriceComponent{
		{Type: "ENERGY", Price: 0.5082, StepSize: 1},
		{Type: "TIME", Price: 0, StepSize: 60},
		{Type: "PARKING_TIME", Price: 0, StepSize: 60},
	}}}}
	b := Tariff{Currency: "EUR", Elements: []TariffElement{{PriceComponents: []PriceComponent{
		{Type: "PARKING_TIME", Price: 0, StepSize: 60},
		{Type: "ENERGY", Price: 0.5082, StepSize: 1},
		{Type: "TIME", Price: 0, StepSize: 60},
	}}}}
	if a.Hash() != b.Hash() {
		t.Fatal("reordered price components changed the hash")
	}
	if a.Elements[0].PriceComponents[0].Type != "ENERGY" || b.Elements[0].PriceComponents[0].Type != "PARKING_TIME" {
		t.Fatal("Hash reordered the caller's components")
	}
}

func TestTariffHashIgnoresWeekdayOrder(t *testing.T) {
	el := func(days ...string) Tariff {
		return Tariff{Currency: "EUR", Elements: []TariffElement{{
			PriceComponents: []PriceComponent{{Type: "ENERGY", Price: 0.39, StepSize: 1}},
			Restrictions:    &Restrictions{StartTime: "22:00", EndTime: "07:00", DayOfWeek: days},
		}}}
	}
	a, b := el("MONDAY", "TUESDAY", "SUNDAY"), el("SUNDAY", "MONDAY", "TUESDAY")
	if a.Hash() != b.Hash() {
		t.Fatal("reordered weekdays changed the hash")
	}
	if b.Elements[0].Restrictions.DayOfWeek[0] != "SUNDAY" {
		t.Fatal("Hash reordered the caller's weekdays")
	}
}

func TestTariffHashSeesRealChanges(t *testing.T) {
	base := func(energy float64, days ...string) Tariff {
		return Tariff{Currency: "EUR", Elements: []TariffElement{{
			PriceComponents: []PriceComponent{{Type: "ENERGY", Price: energy, StepSize: 1}, {Type: "FLAT", Price: 0.35}},
			Restrictions:    &Restrictions{DayOfWeek: days},
		}}}
	}
	cases := map[string][2]Tariff{
		"price":    {base(0.59, "MONDAY"), base(0.62, "MONDAY")},
		"weekdays": {base(0.59, "MONDAY"), base(0.59, "MONDAY", "TUESDAY")},
		"currency": {base(0.59), func() Tariff { t := base(0.59); t.Currency = "CHF"; return t }()},
	}
	for name, c := range cases {
		if c[0].Hash() == c[1].Hash() {
			t.Errorf("%s: a real change kept the same hash", name)
		}
	}
}

func TestFixLocation(t *testing.T) {
	cases := []struct {
		name     string
		country  string
		evse     string
		lat, lon float64
		ok       bool
		wantLat  float64
	}{
		{"Ghent", "BE", "BE*MON*E1", 51.054, 3.717, true, 51.054},
		{"Tenerife", "ES", "ES*IBD*E1", 28.29, -16.63, true, 28.29},
		{"Azores", "PT", "PT*MOB*E1", 37.74, -25.67, true, 37.74},
		{"Lapland", "FI", "FI*FOR*E1", 68.66, 27.54, true, 68.66},
		{"null island", "NL", "NL*ALF*E1", 0, 0, false, 0},
		{"minus one placeholder", "AT", "AT*9UX*E001", -1, -1, false, 0},
		{"Mobilithek placeholder", "DE", "DE*ERO*E1", 1, 1, false, 0},
		{"Dutch site in Iowa", "NL", "NL-ENE-1", 42.32, -79.56, false, 0},
		{"Kortenberg in the Arctic sea", "BE", "BE*MON*E6", 72.099, 0.23, false, 0},
		{"swapped Swiss row", "CH", "CH*EPO*EP1", 7.873597, 46.6691, true, 46.6691},
		{"Réunion, FR prefix", "", "FR*SDE*E1", -21.11, 55.53, true, -21.11},
		{"Réunion, French source", "FR", "REEFLEV7249195", -20.96, 55.66, true, -20.96},
		{"Guadeloupe, lower-case id", "", "fr*abc*e1", 16.24, -61.53, true, 16.24},
		{"out of range", "FR", "FR*X*1", 95, 10, false, 0},
	}
	for _, c := range cases {
		got, ok := Connector{EVSEUID: c.evse, Lat: c.lat, Lon: c.lon}.FixLocation(c.country)
		if ok != c.ok || (ok && got.Lat != c.wantLat) {
			t.Errorf("%s: FixLocation = (%v, %v), want (lat %v, %v)", c.name, got.Lat, ok, c.wantLat, c.ok)
		}
	}
}
