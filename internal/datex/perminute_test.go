package datex

import "testing"

// EnBW publishes its €0.24/min blocking fee as pricePerMinute 14.40; it must
// land as €14.40/hour, not €864/hour. Plausible per-minute values still ×60.
func TestPerMinuteToHourly(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{0.24, 14.4},
		{1.04, 62.4},
		{3.0, 180},
		{14.4, 14.4},
		{7.2, 7.2},
	} {
		if got := perMinuteToHourly(tc.in); got < tc.want-1e-9 || got > tc.want+1e-9 {
			t.Errorf("perMinuteToHourly(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
