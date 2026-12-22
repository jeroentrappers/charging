package normalize

import (
	"encoding/json"
	"testing"

	"github.com/appmire/charging/internal/ocpi"
	"github.com/appmire/charging/internal/pricing"
)

func TestConnectorPowerKW(t *testing.T) {
	cases := []struct {
		name string
		conn ocpi.Connector
		want float64
	}{
		{
			name: "explicit watts, plausible",
			conn: ocpi.Connector{MaxElectricPower: 22000, PowerType: "AC_3_PHASE", MaxVoltage: 230, MaxAmperage: 32},
			want: 22.0,
		},
		{
			name: "DC fast charger, explicit below V*A ceiling",
			conn: ocpi.Connector{MaxElectricPower: 300000, PowerType: "DC", MaxVoltage: 1000, MaxAmperage: 500},
			want: 300.0,
		},
		{
			// NL DOT-NL / Eneco 1000x bug: 230*33*3 = 22.8 kW, but max_electric_power
			// arrives as (230*33)*1000. Must fall back to the V*A estimate.
			name: "eneco 1000x corruption falls back to estimate",
			conn: ocpi.Connector{MaxElectricPower: 7590000, PowerType: "AC_3_PHASE", MaxVoltage: 230, MaxAmperage: 33},
			want: 22.8,
		},
		{
			name: "no explicit power, estimate from V*A single phase",
			conn: ocpi.Connector{PowerType: "AC_1_PHASE", MaxVoltage: 230, MaxAmperage: 32},
			want: 7.4,
		},
		{
			name: "no explicit power, three phase",
			conn: ocpi.Connector{PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 32},
			want: 38.4,
		},
		{
			// Corrupt explicit value with no V*A to cross-check: kept as-is
			// (nothing to fall back to); other guards must catch it downstream.
			name: "corrupt explicit, no V*A available",
			conn: ocpi.Connector{MaxElectricPower: 7590000},
			want: 7590.0,
		},
		{
			name: "legacy 43kW three-phase AC is preserved",
			conn: ocpi.Connector{MaxElectricPower: 43000, PowerType: "AC_3_PHASE", MaxVoltage: 400, MaxAmperage: 63},
			want: 43.0,
		},
		{
			name: "nothing usable",
			conn: ocpi.Connector{},
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := connectorPowerKW(tc.conn); got != tc.want {
				t.Errorf("connectorPowerKW() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A connector listing several tariffs gets the first one the feed publishes,
// not an expired one ahead of it in the list.
func TestFromOCPI_PicksFirstPublishedTariff(t *testing.T) {
	loc := ocpi.Location{
		ID: "L1", Coordinates: ocpi.GeoLocation{Latitude: "60.1", Longitude: "24.9"},
		EVSEs: []ocpi.EVSE{{UID: "FI*EPA*E1", Connectors: []ocpi.Connector{
			{ID: "1", TariffIDs: []string{"EXPIRED", "CURRENT"}},
			{ID: "2", TariffIDs: []string{"GONE"}},
		}}},
	}
	res := FromOCPI("fi", []ocpi.Location{loc}, []ocpi.Tariff{{ID: "CURRENT", Currency: "EUR"}})
	if got := res.Connectors[0].TariffID; got != "CURRENT" {
		t.Errorf("connector 1: tariff %q, want CURRENT", got)
	}
	if got := res.Connectors[1].TariffID; got != "GONE" {
		t.Errorf("connector 2: tariff %q, want the unresolved first id GONE", got)
	}
}

// Tesla's tariffs scope a CONGESTION_TIME fee with two restrictions outside
// OCPI 2.2.1. They must survive normalisation so the UI can show the fee's
// conditions, and the fee must stay out of the comparable price.
func TestFromOCPI_KeepsTeslaCongestionRestrictions(t *testing.T) {
	var tar ocpi.Tariff
	if err := json.Unmarshal([]byte(`{"id":"T1","currency":"EUR","elements":[
		{"price_components":[{"type":"CONGESTION_TIME","price":30,"step_size":60}],
		 "restrictions":{"min_vehicle_soc":80,"min_congestion_threshold":90}},
		{"price_components":[{"type":"ENERGY","price":0.65,"step_size":1}]}]}`), &tar); err != nil {
		t.Fatal(err)
	}
	res := FromOCPI("tesla", nil, []ocpi.Tariff{tar})
	r := res.Tariffs["T1"].Elements[0].Restrictions
	if r == nil || r.MinVehicleSoC == nil || *r.MinVehicleSoC != 80 ||
		r.MinCongestionThreshold == nil || *r.MinCongestionThreshold != 90 {
		t.Fatalf("congestion restrictions lost: %+v", r)
	}
	if got, ok := pricing.Comparable(res.Tariffs["T1"], 250); !ok || got != 0.65*pricing.StandardKWh {
		t.Fatalf("comparable = %v, %v; want energy only (%v)", got, ok, 0.65*pricing.StandardKWh)
	}
}
