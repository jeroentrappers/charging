package pricing

import (
	"math"

	"github.com/appmire/charging/internal/model"
)

// Things that can be wrong with a published tariff, stored in Tariff.Issue.
const (
	// IssueNoEnergyPrice: the operator bills energy but publishes no kWh price.
	IssueNoEnergyPrice = "no_energy_price"
	// IssueEnergyPriceTooLow: the kWh price is too low to be real, usually euros
	// filed in a field meant for cents.
	IssueEnergyPriceTooLow = "energy_price_too_low"
	// IssueCopiedTimeFee: the kWh price or start fee was also filed as the price
	// per minute. That fee is left out; the rest of the tariff is used.
	IssueCopiedTimeFee = "copied_time_fee"
)

// minEnergyPrice is the lowest price per kWh, above zero, taken to be real. Zero
// itself is left alone: free charging exists.
const minEnergyPrice = 0.02

// energyRequired lists the sources whose tariffs are incomplete without a kWh
// price. Mobiflow's operators publish the same start fee with a kWh price on
// their other chargers. In Portugal (Mobi.E) the driver's own supplier bills the
// energy, so what the operator publishes is only part of the price. Elsewhere a
// tariff by time or by session can be the whole price.
var energyRequired = map[string]bool{"mobiflow": true, "pt-mobie": true}

// copiedFeeAllowed lists the sources where equal amounts per kWh and per minute
// are too common at low prices to mean anything.
var copiedFeeAllowed = map[string]bool{"pt-mobie": true}

// Incomplete reports whether the tariff can't give the cost of a session.
func Incomplete(t model.Tariff) bool {
	return t.Issue == IssueNoEnergyPrice || t.Issue == IssueEnergyPriceTooLow
}

// Check looks for known publishing errors in a source's tariff. It returns the
// tariff to store: with Issue set, and without a per-minute fee that is a copy of
// another price. t itself is not changed. Checking a tariff twice is harmless.
func Check(cpoID string, t model.Tariff) model.Tariff {
	var energy, base []float64 // base: prices a per-minute fee may be a copy of
	for _, el := range t.Elements {
		if el.Restrictions != nil && el.Restrictions.Reservation != "" {
			continue
		}
		for _, pc := range el.PriceComponents {
			switch pc.Type {
			case "ENERGY":
				energy = append(energy, pc.Price)
				base = append(base, pc.Price)
			case "FLAT":
				base = append(base, pc.Price)
			}
		}
	}

	issue := ""
	if t.Issue == IssueCopiedTimeFee {
		issue = t.Issue // the copy was already taken out of a stored tariff
	}
	if !copiedFeeAllowed[cpoID] {
		if els, dropped := withoutCopiedFee(t.Elements, base); dropped {
			t.Elements = els
			issue = IssueCopiedTimeFee
		}
	}
	if len(energy) == 0 {
		if energyRequired[cpoID] && len(t.Elements) > 0 {
			issue = IssueNoEnergyPrice
		}
	} else {
		top := 0.0
		for _, p := range energy {
			top = max(top, p)
		}
		if top > 0 && top < minEnergyPrice {
			issue = IssueEnergyPriceTooLow
		}
	}
	t.Issue = issue
	return t
}

// withoutCopiedFee returns the elements without TIME components whose price per
// minute equals one of the base prices. A fee with a grace period is kept: it was
// clearly set up as a blocking fee.
func withoutCopiedFee(els []model.TariffElement, base []float64) ([]model.TariffElement, bool) {
	copied := func(pc model.PriceComponent) bool {
		if pc.Type != "TIME" || pc.AfterMinutes > 0 {
			return false
		}
		for _, b := range base {
			if b > 0 && math.Abs(pc.Price-60*b) < 0.006 { // TIME is per hour
				return true
			}
		}
		return false
	}
	out := make([]model.TariffElement, 0, len(els))
	dropped := false
	for _, el := range els {
		kept := make([]model.PriceComponent, 0, len(el.PriceComponents))
		for _, pc := range el.PriceComponents {
			if copied(pc) {
				dropped = true
				continue
			}
			kept = append(kept, pc)
		}
		if len(kept) == 0 && len(el.PriceComponents) > 0 {
			continue
		}
		el.PriceComponents = kept
		out = append(out, el)
	}
	return out, dropped
}
