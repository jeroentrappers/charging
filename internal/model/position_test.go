package model

import "testing"

func TestKeepPlausible_Placeholders(t *testing.T) {
	at := func(lat, lon float64, cities ...string) (out []Connector) {
		for _, c := range cities {
			out = append(out, Connector{Lat: lat, Lon: lon, City: c})
		}
		return out
	}
	conns := at(54.3246, 7.3641, "Böblingen", "München", "Halle", "Köln", "Ulm", "") // North Sea
	conns = append(conns, at(50.1, 8.2, "Mainz", "mainz ", "Wiesbaden", "Kastel", "Mainz-Kastel")...)
	conns = append(conns, at(48.05, 48.05, "Val-de-Meuse")...) // one coordinate twice
	kept, dropped := KeepPlausible(conns, "FR")
	if dropped != 7 || len(kept) != 5 {
		t.Fatalf("dropped %d, kept %d; want 7 and 5", dropped, len(kept))
	}
	for _, c := range kept {
		if c.Lat != 50.1 {
			t.Errorf("kept %+v", c)
		}
	}
}
