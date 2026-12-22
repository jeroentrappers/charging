package fintraffic

import (
	"testing"

	"github.com/appmire/charging/internal/normalize"
)

func TestAdHocTariffWins(t *testing.T) {
	locs := []locationFeature{{Properties: locationProperties{EVSEs: []evse{{ID: "FI*1", Connectors: []connector{
		{TariffIDs: []string{"member", "adhoc"}},
		{TariffIDs: []string{"gone", "member"}},
	}}}}}}
	ol, ot := ToOCPI(locs, nil, []tariff{{ID: "member", Type: "REGULAR"}, {ID: "adhoc", Type: "AD_HOC_PAYMENT",
		Elements: []tariffElement{{Restrictions: &restrictions{Reservation: "RESERVATION"}}}}})
	r := normalize.FromOCPI("fi", ol, ot)
	if got := r.Connectors[0].TariffID; got != "adhoc" {
		t.Errorf("tariff = %q, want the ad-hoc one", got)
	}
	if got := r.Connectors[1].TariffID; got != "member" {
		t.Errorf("tariff = %q, want the published one", got)
	}
	if got := r.Tariffs["adhoc"].Elements[0].Restrictions.Reservation; got != "RESERVATION" {
		t.Errorf("reservation restriction lost: %q", got)
	}
}
