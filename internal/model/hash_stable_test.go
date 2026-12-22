package model

import "testing"

// The stored tariff versions are compared by this hash, so its value may never
// change for a tariff that does not use a newly added field: every open version
// would be reopened as a "price change".
func TestTariffHashIsStable(t *testing.T) {
	f, d := 22.0, 3600
	tar := Tariff{OCPIID: "x", Currency: "EUR", Elements: []TariffElement{
		{PriceComponents: []PriceComponent{{Type: "ENERGY", Price: 0.5, StepSize: 1}, {Type: "TIME", Price: 6, AfterMinutes: 240}}},
		{PriceComponents: []PriceComponent{{Type: "FLAT", Price: 1}}, Restrictions: &Restrictions{
			StartTime: "22:00", EndTime: "06:00", StartDate: "2026-01-01", EndDate: "2027-01-01",
			MinKWh: &f, MaxPower: &f, MinDuration: &d, DayOfWeek: []string{"MONDAY"}, MinVehicleSoC: &f}},
	}}
	const want = "6cc8b8aeae752a26edd259b4ee396cbb3b41c3963cc4fc04cac7066ca14503ec"
	if got := tar.Hash(); got != want {
		t.Errorf("hash = %s, want %s", got, want)
	}
	tar.Elements[1].Restrictions.Reservation = "RESERVATION"
	if tar.Hash() == want {
		t.Error("a reservation restriction must change the hash")
	}
}
