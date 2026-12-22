package eipa

import (
	"context"
	"strings"
	"testing"
)

// The account token is part of the URL, which must not show up in errors: they
// are stored and shown on the public status page.
func TestErrorsDoNotContainTheToken(t *testing.T) {
	for _, base := range []string{"http://127.0.0.1:1/export-data", "http://bad host/"} {
		_, err := New(base, "SECRETTOKEN").Static(context.Background())
		if err == nil || strings.Contains(err.Error(), "SECRETTOKEN") {
			t.Errorf("%s: err = %v", base, err)
		}
	}
}

func TestPerMinuteFeeStartsWhereItsLabelSays(t *testing.T) {
	tar, ok := buildTariff("x", []dynamicPrice{
		{Literal: "Ad hoc", Price: "2.40", Unit: "kWh"},
		{Literal: "0.50 zł/min (naliczany po 60 min)", Price: "0.50", Unit: "min"},
	})
	if !ok {
		t.Fatal("no tariff")
	}
	if c := tar.Elements[0].PriceComponents[1]; c.Type != "TIME" || c.Price != 30 || c.AfterMinutes != 60 {
		t.Errorf("time component = %+v, want 30/h after 60 min", c)
	}
}
