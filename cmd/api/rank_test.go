package main

import (
	"testing"

	"github.com/appmire/charging/internal/store"
)

func TestSortByWeightedFreeAfterPriced(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	res := []store.NearbyCharger{
		{ID: 1, DistanceM: 1},
		{ID: 2, PriceEUR: f(0), DetourEUR: f(1), DistanceM: 2},
		{ID: 3, PriceEUR: f(12), DistanceM: 3},
		{ID: 4, PriceEUR: f(9), DetourEUR: f(1), DistanceM: 4},
		{ID: 5, PriceEUR: f(5), DistanceM: 5, Avoid: true},
	}
	sortByWeighted(res, false)
	for i, want := range []int64{4, 3, 2, 1, 5} {
		if res[i].ID != want {
			t.Fatalf("place %d = charger %d; want %d", i, res[i].ID, want)
		}
	}
}
