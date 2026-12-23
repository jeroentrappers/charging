// Package pricing turns a structured OCPI tariff into a single comparable
// number: the cost of a fixed "standard session" at a given connector. This is
// what makes "cheapest charger nearby" sortable, since raw tariffs mix per-kWh,
// per-minute and per-session components that aren't directly comparable.
package pricing

import (
	"slices"
	"strings"
	"time"

	"github.com/appmire/charging/internal/model"
)

// StandardKWh is the energy basket used for the comparable price: the cost to
// add this many kWh. Using a fixed basket makes AC and DC chargers comparable
// (a DC charger delivers it faster, so its time-based components cost less).
const StandardKWh = 30.0

// Session describes the basket to price.
type Session struct {
	KWh      float64
	Power    float64   // kW charger tier; used to match power-based tariff restrictions
	AvgPower float64   // effective average kW used to derive duration; 0 -> falls back to Power
	At       time.Time // local start time; time-of-day and weekday restrictions
	Date     time.Time // calendar day for start_date/end_date; zero -> At
}

// date returns the calendar day ("2006-01-02") date restrictions are tested on.
func (s Session) date() string {
	d := s.Date
	if d.IsZero() {
		d = s.At
	}
	return d.Format(time.DateOnly)
}

// duration returns the charging time in hours, using the effective average
// power (which, for DC, is below the rated tier due to the charging curve).
func (s Session) duration() float64 {
	p := s.AvgPower
	if p <= 0 {
		p = s.Power
	}
	if p <= 0 {
		return 0
	}
	return s.KWh / p
}

// referenceTime is a fixed, deterministic moment (a Wednesday, 12:00 UTC) used
// when computing the stored comparable price, so historical trend statistics
// compare like-for-like over time regardless of when ingestion ran. The live
// "cheapest right now" path may instead evaluate at the actual request time.
func referenceTime() time.Time {
	return time.Date(2024, 1, 3, 12, 0, 0, 0, time.UTC)
}

// Comparable returns the cost of the standard session for a connector under the
// given tariff, evaluated at the deterministic reference time. ok is false when
// the tariff yields no priceable components (treated as "unknown", never zero).
func Comparable(t model.Tariff, powerKW float64) (cost float64, ok bool) {
	return Evaluate(t, Session{KWh: StandardKWh, Power: powerKW, At: referenceTime(), Date: today()})
}

// today is the day stored prices test start_date/end_date on. The time of day
// and weekday of a stored price are fixed (referenceTime), but the validity of a
// dated element is not: at a fixed date every current promotion would be "not
// started yet" and every expired one still running.
var today = time.Now

// Evaluate computes the total cost of a session under a tariff.
//
// OCPI semantics: tariff elements are ordered; for each dimension the first
// element whose restrictions match and that carries a component of that
// dimension provides the price. ENERGY and FLAT are decided once for the whole
// session. TIME is decided per part of the session (see timeCost), because a
// duration restriction starts or ends a price during the session. PARKING_TIME
// is excluded from the charging-session comparable.
//
// Elements outside their start_date/end_date are skipped, unless that leaves the
// tariff without any component: the operator still publishes it, so its dates
// are then taken to be out of date.
//
// testdata/vectors.json pins this behaviour; web/src/pricing.ts must agree.
// An incomplete tariff (see Check) has no price: part of the cost is missing.
func Evaluate(t model.Tariff, s Session) (float64, bool) {
	if Incomplete(t) {
		return 0, false
	}
	if total, ok := evaluate(t, s, s.date()); ok {
		return total, true
	}
	return evaluate(t, s, "")
}

// evaluate prices a session, testing date restrictions on the given day ("" to
// ignore them).
func evaluate(t model.Tariff, s Session, date string) (float64, bool) {
	hours := s.duration()

	energy, energyOK := firstComponent(t, s, hours, date, "ENERGY")
	flat, flatOK := firstComponent(t, s, hours, date, "FLAT")
	timeTotal, timeOK := timeCost(t, s, hours, date)

	if !energyOK && !flatOK && !timeOK {
		return 0, false
	}

	total := timeTotal
	if energyOK {
		total += energy.Price * s.KWh
	}
	if flatOK {
		total += flat.Price
	}
	return round4(total), true
}

// timeCost bills the TIME dimension piecewise. The session is split at every
// min_duration/max_duration bound inside it, and each part takes the first
// matching element with a TIME component: "€6/h after 4 hours" bills only what
// lies past the fourth hour. A component's AfterMinutes grace makes the part
// before that offset free. ok is false when no part has a TIME component.
func timeCost(t model.Tariff, s Session, hours float64, date string) (total float64, ok bool) {
	secs := hours * 3600
	bounds := []float64{0, secs}
	for _, el := range t.Elements {
		if r := el.Restrictions; r != nil {
			for _, d := range []*int{r.MinDuration, r.MaxDuration} {
				if d != nil && float64(*d) > 0 && float64(*d) < secs {
					bounds = append(bounds, float64(*d))
				}
			}
		}
	}
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
	if len(bounds) == 1 {
		return 0, false // no duration known: the time price is unknown, not free
	}
	for i := 1; i < len(bounds); i++ {
		from, to := bounds[i-1], bounds[i]
		pc, found := firstTimeComponent(t, s, from, to, date)
		if !found {
			continue
		}
		ok = true
		if billable := to - max(from, float64(pc.AfterMinutes)*60); billable > 0 {
			total += pc.Price * billable / 3600
		}
	}
	return total, ok
}

func firstTimeComponent(t model.Tariff, s Session, from, to float64, date string) (model.PriceComponent, bool) {
	for _, el := range t.Elements {
		r := el.Restrictions
		if !matches(r, s, date) {
			continue
		}
		if r != nil && (r.MinDuration != nil && from < float64(*r.MinDuration) ||
			r.MaxDuration != nil && to > float64(*r.MaxDuration)) {
			continue
		}
		for _, pc := range el.PriceComponents {
			if pc.Type == "TIME" {
				return pc, true
			}
		}
	}
	return model.PriceComponent{}, false
}

// firstComponent finds the first matching element carrying dimension. Duration
// restrictions are tested against the length of the whole session.
func firstComponent(t model.Tariff, s Session, hours float64, date, dimension string) (model.PriceComponent, bool) {
	secs := hours * 3600
	for _, el := range t.Elements {
		r := el.Restrictions
		if !matches(r, s, date) {
			continue
		}
		if r != nil && (r.MinDuration != nil && secs < float64(*r.MinDuration) ||
			r.MaxDuration != nil && secs > float64(*r.MaxDuration)) {
			continue
		}
		for _, pc := range el.PriceComponents {
			if pc.Type == dimension {
				return pc, true
			}
		}
	}
	return model.PriceComponent{}, false
}

// matches tests every restriction except the duration bounds, which depend on
// the dimension being priced.
func matches(r *model.Restrictions, s Session, date string) bool {
	if r == nil {
		return true
	}
	if r.Reservation != "" {
		return false // the price of reserving a charger, not of charging
	}
	if date != "" && !withinDates(r.StartDate, r.EndDate, date) {
		return false
	}
	if len(r.DayOfWeek) > 0 && !containsDay(r.DayOfWeek, s.At.Weekday()) {
		return false
	}
	if !withinTimeOfDay(r.StartTime, r.EndTime, s.At) {
		return false
	}
	if r.MinKWh != nil && s.KWh < *r.MinKWh {
		return false
	}
	if r.MaxKWh != nil && s.KWh > *r.MaxKWh {
		return false
	}
	if r.MinPower != nil && s.Power < *r.MinPower {
		return false
	}
	if r.MaxPower != nil && s.Power > *r.MaxPower {
		return false
	}
	return true
}

// withinDates reports whether day lies in [start, end): OCPI's end_date is
// exclusive. Bounds that are empty or not a date are ignored.
func withinDates(start, end, day string) bool {
	if s, ok := dateOnly(start); ok && day < s {
		return false
	}
	if e, ok := dateOnly(end); ok && day >= e {
		return false
	}
	return true
}

func dateOnly(s string) (string, bool) {
	if len(s) > len(time.DateOnly) {
		s = s[:len(time.DateOnly)]
	}
	_, err := time.Parse(time.DateOnly, s)
	return s, err == nil
}

var weekdayCode = map[time.Weekday]string{
	time.Monday: "MONDAY", time.Tuesday: "TUESDAY", time.Wednesday: "WEDNESDAY",
	time.Thursday: "THURSDAY", time.Friday: "FRIDAY", time.Saturday: "SATURDAY",
	time.Sunday: "SUNDAY",
}

func containsDay(days []string, wd time.Weekday) bool {
	want := weekdayCode[wd]
	for _, d := range days {
		if strings.EqualFold(strings.TrimSpace(d), want) {
			return true
		}
	}
	return false
}

// withinTimeOfDay reports whether t's HH:MM falls in [start,end). Empty bounds
// mean "no restriction". An end <= start is treated as an overnight window.
func withinTimeOfDay(start, end string, t time.Time) bool {
	if start == "" && end == "" {
		return true
	}
	cur := t.Hour()*60 + t.Minute()
	s := parseHM(start, 0)
	e := parseHM(end, 24*60)
	if e <= s { // overnight window, e.g. 22:00-06:00
		return cur >= s || cur < e
	}
	return cur >= s && cur < e
}

func parseHM(s string, def int) int {
	if len(s) < 4 || !strings.Contains(s, ":") {
		return def
	}
	parts := strings.SplitN(s, ":", 2)
	h := atoi(parts[0], -1)
	m := atoi(parts[1], -1)
	if h < 0 || m < 0 {
		return def
	}
	return h*60 + m
}

func atoi(s string, def int) int {
	n := 0
	for _, c := range strings.TrimSpace(s) {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func round4(f float64) float64 {
	return float64(int64(f*10000+0.5)) / 10000
}
