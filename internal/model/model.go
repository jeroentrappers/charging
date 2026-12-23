// Package model holds the canonical domain types shared across ingestion,
// pricing, and storage. They are deliberately decoupled from the OCPI wire
// format so that additional source protocols (e.g. DATEX II, mandatory on
// Belgian NAPs from 2026-04-14) can map into the same model later.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
)

// Current type of a connector.
const (
	CurrentAC = "AC"
	CurrentDC = "DC"
)

// Connector is one physical plug (the unit we track and price).
type Connector struct {
	CPOID       string
	EVSEUID     string
	ConnectorID string

	Lat, Lon    float64
	PowerKW     float64
	PlugType    string // OCPI connector standard, e.g. IEC_62196_T2_COMBO
	CurrentType string // AC | DC
	Name        string
	Address     string
	PostalCode  string
	City        string

	EVSEStatus string // raw OCPI EVSE status (AVAILABLE, CHARGING, ...)
	TariffID   string // reference into the tariff map; "" if none
}

// Available reports whether this connector's EVSE is ready to use.
func (c Connector) Available() bool { return c.EVSEStatus == "AVAILABLE" }

// PriceComponent mirrors an OCPI price component (currency-neutral).
type PriceComponent struct {
	Type     string  `json:"type"` // ENERGY | FLAT | TIME | PARKING_TIME | CONGESTION_TIME (Tesla)
	Price    float64 `json:"price"`
	StepSize int     `json:"step_size"`
	// AfterMinutes is a grace threshold for a TIME component: the per-minute
	// price is only charged once a session passes this many minutes (a German
	// NAP ad-hoc "blocking fee" convention, stated as free text since DATEX II
	// has no structured field for it). 0 = charged from the start.
	AfterMinutes int `json:"after_minutes,omitempty"`
}

// Restrictions limits when/how a tariff element applies.
type Restrictions struct {
	StartTime   string   `json:"start_time,omitempty"`
	EndTime     string   `json:"end_time,omitempty"`
	StartDate   string   `json:"start_date,omitempty"`
	EndDate     string   `json:"end_date,omitempty"`
	MinKWh      *float64 `json:"min_kwh,omitempty"`
	MaxKWh      *float64 `json:"max_kwh,omitempty"`
	MinPower    *float64 `json:"min_power,omitempty"`
	MaxPower    *float64 `json:"max_power,omitempty"`
	MinDuration *int     `json:"min_duration,omitempty"`
	MaxDuration *int     `json:"max_duration,omitempty"`
	DayOfWeek   []string `json:"day_of_week,omitempty"`
	// Reservation (RESERVATION | RESERVATION_EXPIRES) marks an element that
	// prices reserving the charger; it never applies to a charging session.
	Reservation string `json:"reservation,omitempty"`
	// Tesla extensions to OCPI 2.2.1, carried so the CONGESTION_TIME fee can
	// be shown with its conditions: minimum battery state of charge (%) and
	// minimum site occupancy (%). Pricing ignores them.
	MinVehicleSoC          *float64 `json:"min_vehicle_soc,omitempty"`
	MinCongestionThreshold *float64 `json:"min_congestion_threshold,omitempty"`
}

// TariffElement is a set of price components with optional restrictions.
type TariffElement struct {
	PriceComponents []PriceComponent `json:"price_components"`
	Restrictions    *Restrictions    `json:"restrictions,omitempty"`
}

// Tariff is a normalized, currency-aware ad-hoc tariff.
type Tariff struct {
	OCPIID   string          `json:"ocpi_id"`
	Currency string          `json:"currency"`
	Elements []TariffElement `json:"elements"`
	// Issue names what is wrong with the published tariff, if anything (see
	// pricing.Check). It is our remark, not part of the content hash.
	Issue       string    `json:"issue,omitempty"`
	LastUpdated time.Time `json:"-"` // excluded from the content hash
}

// Hash returns a stable content hash of the tariff's pricing structure,
// independent of element ordering and ignoring last_updated. Two tariffs with
// the same hash are considered economically identical, so no new historical
// version is recorded.
//
// Ordering is ignored at every level, not just across elements: NDW's DOT-NL
// file lists the same element's price components (ENERGY, TIME, PARKING_TIME)
// in a different order from day to day, and the restriction's weekdays can move
// too. Hashing them in feed order opened a new version for an unchanged price
// every day, so a charger alternated between two "different" tariffs.
func (t Tariff) Hash() string {
	h := sha256.New()
	h.Write([]byte(t.Currency))
	h.Write([]byte{0})
	// Canonicalize: sort element fingerprints so ordering can't change the hash.
	prints := make([]string, 0, len(t.Elements))
	for _, el := range t.Elements {
		b, _ := json.Marshal(canonicalElement(el))
		prints = append(prints, string(b))
	}
	slices.Sort(prints)
	for _, p := range prints {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalElement returns a copy of el with its price components and weekdays
// in a fixed order, for hashing. el itself is left untouched: callers keep the
// feed's order for storage and display.
func canonicalElement(el TariffElement) TariffElement {
	out := TariffElement{PriceComponents: slices.Clone(el.PriceComponents)}
	slices.SortFunc(out.PriceComponents, func(a, b PriceComponent) int {
		ab, _ := json.Marshal(a)
		bb, _ := json.Marshal(b)
		return strings.Compare(string(ab), string(bb))
	})
	if el.Restrictions != nil {
		r := *el.Restrictions
		r.DayOfWeek = slices.Clone(r.DayOfWeek)
		slices.Sort(r.DayOfWeek)
		out.Restrictions = &r
	}
	return out
}

// Components returns the tariff serialized for storage in price_components jsonb.
func (t Tariff) Components() ([]byte, error) { return json.Marshal(t) }

// FixLocation checks the connector's coordinates against the area we cover
// and returns the connector to store, or ok=false to leave it out. Some feeds
// fill a missing position with a placeholder — (0,0), (-1,-1), or (1,1) for a
// German operator on Mobilithek — or put a Dutch site in Iowa; those land far
// from anything and are better left out until the publisher fixes them. A
// position that only fits once latitude and longitude are swapped (Swiss SFOE
// rows) is swapped back.
//
// Mainland Europe and its islands fit one box (Canaries to the North Cape,
// Azores to the Urals' foothills). The only overseas chargers we carry are
// France's (Réunion, the Antilles, Guyane, ...), so a French source (country
// "FR") or a French EVSE id may sit outside it.
func (c Connector) FixLocation(country string) (Connector, bool) {
	lat, lon := c.Lat, c.Lon
	if math.IsNaN(lat) || math.IsNaN(lon) || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return c, false
	}
	if math.Abs(lat) <= 1.5 && math.Abs(lon) <= 1.5 { // placeholder near null island
		return c, false
	}
	if math.Abs(lat-lon) < 0.0005 { // one coordinate filed as both
		return c, false
	}
	if inEurope(lat, lon) {
		return c, true
	}
	if strings.EqualFold(country, "FR") || strings.HasPrefix(strings.ToUpper(c.EVSEUID), "FR") {
		return c, true
	}
	if inEurope(lon, lat) {
		c.Lat, c.Lon = lon, lat
		return c, true
	}
	return c, false
}

func inEurope(lat, lon float64) bool { return lat >= 27 && lat <= 72 && lon >= -32 && lon <= 45 }

// maxCitiesPerPoint is how many different cities chargers at one exact position
// can name before the position is taken to be a placeholder. A site on a boundary
// or spelled in several ways names two or three; a publisher's default position
// (its head office, the middle of Berlin, a spot in the North Sea) names many.
const maxCitiesPerPoint = 4

type point struct{ lat, lon float64 }

func (c Connector) point() point {
	return point{math.Round(c.Lat*1e5) / 1e5, math.Round(c.Lon*1e5) / 1e5}
}

// sharedPlaceholders returns the positions named by chargers in more than
// maxCitiesPerPoint cities.
func sharedPlaceholders(conns []Connector) map[point]bool {
	cities := map[point]map[string]bool{}
	for _, c := range conns {
		city := strings.ToLower(strings.TrimSpace(c.City))
		if city == "" {
			continue
		}
		p := c.point()
		if cities[p] == nil {
			cities[p] = map[string]bool{}
		}
		cities[p][city] = true
	}
	out := map[point]bool{}
	for p, names := range cities {
		if len(names) > maxCitiesPerPoint {
			out[p] = true
		}
	}
	return out
}

// KeepPlausible returns conns with implausible locations fixed or left out
// (see FixLocation and sharedPlaceholders), and how many it left out. It filters in place.
func KeepPlausible(conns []Connector, country string) ([]Connector, int) {
	shared := sharedPlaceholders(conns)
	kept := conns[:0]
	for _, c := range conns {
		if shared[c.point()] {
			continue
		}
		if fixed, ok := c.FixLocation(country); ok {
			kept = append(kept, fixed)
		}
	}
	return kept, len(conns) - len(kept)
}
