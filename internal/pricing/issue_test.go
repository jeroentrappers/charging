package pricing

import (
	"testing"

	"github.com/appmire/charging/internal/model"
)

func tariff(pcs ...model.PriceComponent) model.Tariff {
	return model.Tariff{Currency: "EUR", Elements: []model.TariffElement{{PriceComponents: pcs}}}
}

func pc(typ string, price float64) model.PriceComponent {
	return model.PriceComponent{Type: typ, Price: price}
}

func TestCheck(t *testing.T) {
	grace := pc("TIME", 6)
	grace.AfterMinutes = 240
	for _, tc := range []struct {
		name, cpo string
		in        model.Tariff
		issue     string
		time      bool // a TIME component is left
		priced    bool
	}{
		{"start fee without kWh price", "mobiflow", tariff(pc("FLAT", 0.24)), IssueNoEnergyPrice, false, false},
		{"start and time fee without kWh price", "mobiflow", tariff(pc("FLAT", 0.24), pc("TIME", 0.6)), IssueNoEnergyPrice, true, false},
		{"complete", "mobiflow", tariff(pc("FLAT", 0.24), pc("ENERGY", 0.5)), "", false, true},
		{"operator part only", "pt-mobie", tariff(pc("TIME", 1.2)), IssueNoEnergyPrice, true, false},
		{"billed by time only", "tesla", tariff(pc("TIME", 62)), "", true, true},
		{"billed by session only", "fi-fintraffic", tariff(pc("FLAT", 4.99)), "", false, true},
		{"euros filed as cents", "at-econtrol", tariff(pc("ENERGY", 0.0059)), IssueEnergyPriceTooLow, false, false},
		{"free", "at-econtrol", tariff(pc("ENERGY", 0)), "", false, true},
		{"kWh price copied per minute", "mob-x", tariff(pc("ENERGY", 0.56), pc("TIME", 33.6)), IssueCopiedTimeFee, false, true},
		{"start fee copied per minute", "ecomovement", tariff(pc("ENERGY", 0.4), pc("FLAT", 0.605), pc("TIME", 36.3)), IssueCopiedTimeFee, false, true},
		{"equal amounts in Portugal", "pt-mobie", tariff(pc("ENERGY", 0.1), pc("TIME", 6)), "", true, true},
		{"blocking fee with grace", "mob-x", tariff(pc("ENERGY", 0.1), grace), "", true, true},
		{"free per minute", "mob-x", tariff(pc("ENERGY", 0), pc("TIME", 0)), "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := tc.in.Hash()
			got := Check(tc.cpo, tc.in)
			if tc.in.Hash() != before {
				t.Error("input was changed")
			}
			hasTime := false
			for _, el := range got.Elements {
				for _, c := range el.PriceComponents {
					hasTime = hasTime || c.Type == "TIME"
				}
			}
			_, ok := Headline(got, 50, model.CurrentDC, DefaultVehicle)
			if got.Issue != tc.issue || hasTime != tc.time || ok != tc.priced {
				t.Errorf("issue=%q time=%v priced=%v; want %q %v %v", got.Issue, hasTime, ok, tc.issue, tc.time, tc.priced)
			}
			if again := Check(tc.cpo, got); again.Issue != got.Issue || again.Hash() != got.Hash() {
				t.Errorf("a second check changed it: %+v", again)
			}
		})
	}
}
