package datex

// AFIR (Alternative Fuels Infrastructure Regulation) DATEX II v3 Recharging
// profile parser. Unlike the locations-only profile in datex.go, the German
// AFIR feed carries ad-hoc pricing (EnergyRate / EnergyPrice) on the static
// EnergyInfrastructureTablePublication and live status + price updates on a
// separate EnergyInfrastructureStatusPublication.
//
// Matching is by local element name (namespace-agnostic), so the parser works
// regardless of which xmlns prefixes a publisher uses.

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/appmire/charging/internal/model"
)

// ---- Static publication (EnergyInfrastructureTablePublication) ----

// afirCreatorXML is the publicationCreator (country + NAP id) — used on the
// push path to derive which CPO a payload belongs to.
type afirCreatorXML struct {
	Country            string `xml:"country"`
	NationalIdentifier string `xml:"nationalIdentifier"`
}

// Publishers differ in their envelope: Mobilithek wraps the publication in a
// container with a <payload> child, while EnergyVision's document root IS the
// payload element. Each pub struct therefore embeds its body twice — once for
// the root's own children, once under "payload" — and merges the two.
type afirStaticBody struct {
	Creator afirCreatorXML `xml:"publicationCreator"`
	Sites   []afirSite     `xml:"energyInfrastructureTable>energyInfrastructureSite"`
}

type afirStaticPub struct {
	afirStaticBody
	Wrapped afirStaticBody `xml:"payload"`
}

func (p afirStaticPub) allSites() []afirSite {
	return append(append([]afirSite(nil), p.Sites...), p.Wrapped.Sites...)
}

func (p afirStaticPub) creator() afirCreatorXML {
	if p.Creator != (afirCreatorXML{}) {
		return p.Creator
	}
	return p.Wrapped.Creator
}

type afirSite struct {
	Name       string     `xml:"name>values>value"`
	Latitude   float64    `xml:"locationReference>pointByCoordinates>pointCoordinates>latitude"`
	Longitude  float64    `xml:"locationReference>pointByCoordinates>pointCoordinates>longitude"`
	PostalCode string     `xml:"locationReference>_pointLocationExtension>facilityLocation>address>postcode"`
	City       string     `xml:"locationReference>_pointLocationExtension>facilityLocation>address>city"`
	Operator   string     `xml:"operator>name>values>value"`
	Brand      string     `xml:"brand>values>value"`
	Rates      []afirRate `xml:"energyRate"`
	// Accept the energyProduct wrapper at the site level too (see afirStation).
	ProductRates []afirRate    `xml:"energyProduct>energyRate"`
	Stations     []afirStation `xml:"energyInfrastructureStation"`

	// Some publishers (EnergyVision) carry the site location on an
	// aegi:entrance PointLocation instead of locationReference, with the AFIR
	// facility address (multilingual city, typed address lines) under
	// _locationExtension. Used as fallbacks when the primary paths are empty.
	EntLatitude  float64        `xml:"entrance>pointByCoordinates>pointCoordinates>latitude"`
	EntLongitude float64        `xml:"entrance>pointByCoordinates>pointCoordinates>longitude"`
	EntPostcode  string         `xml:"entrance>_locationExtension>afirFacilityLocation>address>postcode"`
	EntCity      string         `xml:"entrance>_locationExtension>afirFacilityLocation>address>city>values>value"`
	EntLines     []afirAddrLine `xml:"entrance>_locationExtension>afirFacilityLocation>address>addressLine"`
}

// rates returns the site's rates from either placement (direct or nested under
// energyProduct).
func (s afirSite) rates() []afirRate {
	if len(s.Rates) > 0 {
		return s.Rates
	}
	return s.ProductRates
}

type afirAddrLine struct {
	Type string `xml:"type"`
	Text string `xml:"text>values>value"`
}

// lat/lon/postcode/city resolve the primary location path with the entrance
// fallback.
func (s afirSite) lat() float64 {
	if s.Latitude != 0 {
		return s.Latitude
	}
	return s.EntLatitude
}

func (s afirSite) lon() float64 {
	if s.Longitude != 0 {
		return s.Longitude
	}
	return s.EntLongitude
}

func (s afirSite) postcode() string {
	if s.PostalCode != "" {
		return s.PostalCode
	}
	return s.EntPostcode
}

func (s afirSite) city() string {
	if s.City != "" {
		return s.City
	}
	return s.EntCity
}

// street composes "Street 12" from typed address lines, in line order.
func (s afirSite) street() string {
	var street, nr string
	for _, l := range s.EntLines {
		switch strings.ToLower(l.Type) {
		case "street":
			street = l.Text
		case "housenumber":
			nr = l.Text
		}
	}
	if street != "" && nr != "" {
		return street + " " + nr
	}
	return street
}

// operator falls back to the brand (EnergyVision publishes no operator element)
// so cards still get a recognisable name.
func (s afirSite) operator() string {
	if s.Operator != "" {
		return s.Operator
	}
	return s.Brand
}

type afirStation struct {
	Rates []afirRate `xml:"energyRate"`
	// Like the refill point, the station may carry the rate directly or nested
	// under energyProduct. EnergyVision moved its station-wide ad-hoc rate to
	// energyProduct>energyRate in 2026-07, which the bare mapping missed.
	ProductRates []afirRate        `xml:"energyProduct>energyRate"`
	RefillPoints []afirRefillPoint `xml:"refillPoint"`
}

// rates returns the station's rates from either placement (direct or nested
// under energyProduct).
func (st afirStation) rates() []afirRate {
	if len(st.Rates) > 0 {
		return st.Rates
	}
	return st.ProductRates
}

type afirRefillPoint struct {
	ID         string          `xml:"id,attr"`
	Connectors []xmlConnectorW `xml:"connector"`
	Rates      []afirRate      `xml:"energyRate"`
	// The AFIR schema nests the rate under energyProduct; some publishers put it
	// directly on the refillPoint. Accept both (our own publisher uses the former).
	ProductRates []afirRate `xml:"energyProduct>energyRate"`
}

// xmlConnectorW is one connector element as read from a publication.
type xmlConnectorW struct {
	ConnectorType string  `xml:"connectorType"`
	ChargingMode  string  `xml:"chargingMode"`     // mode3AC3p (AC), mode4 (DC), ...
	MaxPowerW     float64 `xml:"maxPowerAtSocket"` // watts
}

// orOne returns the published connectors, or a single blank one: a refill point
// that describes no connector is still a place to charge.
func orOne(cs []xmlConnectorW) []xmlConnectorW {
	if len(cs) == 0 {
		return make([]xmlConnectorW, 1)
	}
	return cs
}

// rates returns the refill point's rates from either placement (direct or nested
// under energyProduct).
func (rp afirRefillPoint) rates() []afirRate {
	if len(rp.Rates) > 0 {
		return rp.Rates
	}
	return rp.ProductRates
}

// afirRate is an EnergyRate: a currency + a policy (ad-hoc vs contract) + a set
// of EnergyPrice components.
type afirRate struct {
	RatePolicyAttr string      `xml:"ratePolicy,attr"`
	RatePolicyElem string      `xml:"ratePolicy"`
	Currency       string      `xml:"applicableCurrency"`
	Prices         []afirPrice `xml:"energyPrice"`
}

func (r afirRate) policy() string {
	if r.RatePolicyAttr != "" {
		return r.RatePolicyAttr
	}
	return r.RatePolicyElem
}

func (r afirRate) isAdHoc() bool {
	return strings.Contains(strings.ToLower(r.policy()), "hoc")
}

// afirPrice is an EnergyPrice element.
type afirPrice struct {
	PriceType   string  `xml:"priceType"`
	Value       float64 `xml:"value"`
	TaxIncluded *bool   `xml:"taxIncluded"` // nil: not stated
	TaxRate     float64 `xml:"taxRate"`
	// AddInfo holds any additionalInformation text values — where German NAP
	// ad-hoc tariffs state a per-minute grace threshold in prose (see GraceMinutes).
	AddInfo []string `xml:"additionalInformation>values>value"`
	// FromMinute is the AFIR structured grace threshold: this price only applies
	// once the session passes that many minutes (see GraceMinutes).
	FromMinute int `xml:"timeBasedApplicability>fromMinute"`
}

// ---- Status publication (EnergyInfrastructureStatusPublication) ----

type afirStatusBody struct {
	Creator afirCreatorXML `xml:"publicationCreator"`
	// Publishers wrap station statuses under either energyInfrastructureStatus
	// or energyInfrastructureSiteStatus (e.g. DELND, EnergyVision). Accept both.
	Stations     []afirStationStatus `xml:"energyInfrastructureStatus>energyInfrastructureStationStatus"`
	SiteStations []afirStationStatus `xml:"energyInfrastructureSiteStatus>energyInfrastructureStationStatus"`
}

type afirStatusPub struct {
	afirStatusBody
	Wrapped afirStatusBody `xml:"payload"`
}

func (p afirStatusPub) allStations() []afirStationStatus {
	out := append(append([]afirStationStatus(nil), p.Stations...), p.SiteStations...)
	return append(append(out, p.Wrapped.Stations...), p.Wrapped.SiteStations...)
}

func (p afirStatusPub) creator() afirCreatorXML {
	if p.Creator != (afirCreatorXML{}) {
		return p.Creator
	}
	return p.Wrapped.Creator
}

type afirStationStatus struct {
	RefillPoints []afirRefillPointStatus `xml:"refillPointStatus"`
	// Some publishers (e.g. EnergyVision) attach the ad-hoc price update to the
	// station rather than to each refill point; it then applies to every refill
	// point in the station that has no update of its own.
	UpdateRates []afirPrice `xml:"energyRateUpdate>energyPrice"`
	UpdateCurr  string      `xml:"energyRateUpdate>applicableCurrency"`
}

type afirRefillPointStatus struct {
	Reference   afirReference `xml:"reference"`
	Status      string        `xml:"status"`
	UpdateRates []afirPrice   `xml:"energyRateUpdate>energyPrice"`
	UpdateCurr  string        `xml:"energyRateUpdate>applicableCurrency"`
	// Portugal's Mobi.E publishes the live ad-hoc price differently: instead of
	// an energyRateUpdate it attaches a GeneralRateInformation to each
	// electricEnergyMixOverride, priced with the DATEX II pricingPolicy
	// vocabulary. One override per price dimension (energy / time / session), so
	// a point's full tariff is the set of them.
	MixRates []afirMixRate `xml:"electricEnergyMixOverride>rates"`
}

// afirMixRate is one pricingPolicy + amount pair (Mobi.E encoding).
type afirMixRate struct {
	Currency string  `xml:"applicableCurrency"`
	Policy   string  `xml:"energyPricingPolicy>pricingPolicy"`
	Fee      float64 `xml:"energyPricingPolicy>minimumDeliveryFee"`
}

// mixComponents converts pricingPolicy-encoded rates into price components.
//
// Zero-valued policies are dropped rather than priced as free: a 0.00 fee in
// this feed means "this dimension isn't charged / isn't published", and keeping
// it would let a point with no published price at all rank as the cheapest
// charger anywhere. A point whose every dimension is 0 therefore yields no
// tariff and shows as unpriced.
func mixComponents(rates []afirMixRate) []model.PriceComponent {
	var comps []model.PriceComponent
	for _, r := range rates {
		if r.Fee <= 0 {
			continue
		}
		switch strings.ToLower(r.Policy) {
		case "priceperdeliveryunit": // per kWh
			comps = append(comps, model.PriceComponent{Type: "ENERGY", Price: r.Fee})
		case "priceperchargingtime", "priceperminute": // per minute -> our TIME is per hour
			comps = append(comps, model.PriceComponent{Type: "TIME", Price: round1(r.Fee * 60)})
		case "flatrate", "baseprice": // per session
			comps = append(comps, model.PriceComponent{Type: "FLAT", Price: r.Fee})
		default: // pricePerParkingTime, other -> not part of the charge price
		}
	}
	return dedupeComponents(comps)
}

// mixCurrency returns the currency the mix rates are quoted in (EUR default).
func mixCurrency(rates []afirMixRate) string {
	for _, r := range rates {
		if r.Currency != "" {
			return r.Currency
		}
	}
	return "EUR"
}

// afirReference is a DATEX II reference back to a static element. The id is
// usually an attribute, but may instead be carried as element text.
type afirReference struct {
	ID          string `xml:"id,attr"`
	TargetClass string `xml:"targetClass,attr"`
	Text        string `xml:",chardata"`
}

func (s afirRefillPointStatus) refID() string {
	if s.Reference.ID != "" {
		return s.Reference.ID
	}
	return strings.TrimSpace(s.Reference.Text)
}

// ---- Mapping tables ----

// connectorTypePlug maps DATEX II ConnectorTypeEnum values to canonical OCPI
// connector standards. Unknown values pass through uppercased.
var connectorTypePlug = map[string]string{
	"iec62196t2":      "IEC_62196_T2",
	"iec62196t2combo": "IEC_62196_T2_COMBO",
	"chademo":         "CHADEMO",
	"iec62196t1":      "IEC_62196_T1",
	"domesticf":       "DOMESTIC_F",
}

func mapPlug(connectorType string) string {
	if connectorType == "" {
		return ""
	}
	if v, ok := connectorTypePlug[strings.ToLower(connectorType)]; ok {
		return v
	}
	return strings.ToUpper(connectorType)
}

// afirCurrentType decides AC vs DC from connector type and charging mode.
func afirCurrentType(connectorType, chargingMode string) string {
	ct := strings.ToLower(connectorType)
	if strings.Contains(ct, "combo") || strings.Contains(ct, "chademo") {
		return model.CurrentDC
	}
	return currentType(chargingMode) // reuse datex.go's mode logic
}

// statusVocab maps a RefillPointStatusEnum value to our EVSE status vocabulary.
func statusVocab(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "available":
		return "AVAILABLE"
	case "occupied", "charging", "reserved", "blocked":
		return "CHARGING"
	case "outoforder", "faulted", "inoperative", "outofstock", "unavailable":
		return "OUTOFORDER"
	default: // planned, removed, unknown, ""
		return "UNKNOWN"
	}
}

// graceRe matches a grace threshold stated in free text, e.g. "erst nach 240
// Minuten", "ab der 241. Minute", "nach 4 Stunden", "after 30 min", "à partir de
// 90 minutes", "po 60 min". DATEX II had no structured field for this
// (MobilithekDE AFIR-DATEX-II issue #8), so German NAP ad-hoc tariffs put it in a
// price's additionalInformation. Groups: 1 = number, 2 = ordinal mark, 3 = unit.
//
// Hours only count when spelled in a way that cannot be a time of day: "à partir
// de 22 h" and "vanaf 22 uur" mean ten in the evening.
var graceRe = regexp.MustCompile(`(?i)(?:^|[^\pL])(?:nach|ab|after|from|[àa] partir de|apr[eè]s|vanaf|na|po|od)\s+(?:der\s+|the\s+|la\s+|de\s+)?(\d+)(\.|st|nd|rd|th|e|ème)?\s*(min|stunde|std|hour|godz)`)

// GraceMinutes returns the threshold N (minutes) after which a per-minute price
// starts to apply, parsed from free text; 0 if none is stated (the fee applies
// from the start). A fee charged "from the 241st minute" starts after 240.
func GraceMinutes(texts ...string) int {
	for _, s := range texts {
		m := graceRe.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if !strings.EqualFold(m[3], "min") {
			return n * 60
		}
		if m[2] != "" && n > 0 {
			n--
		}
		return n
	}
	return 0
}

// priceComponents converts EnergyPrice elements into our PriceComponents, as the
// driver-facing (tax-inclusive) price. country is the publisher's, for the VAT of
// net prices that state no rate.
func priceComponents(prices []afirPrice, country string) []model.PriceComponent {
	var comps []model.PriceComponent
	for _, p := range prices {
		v := grossPrice(p.Value, p.TaxIncluded, p.TaxRate, country)
		switch strings.ToLower(p.PriceType) {
		case "priceperkwh":
			comps = append(comps, model.PriceComponent{Type: "ENERGY", Price: v})
		case "priceperminute":
			comps = append(comps, model.PriceComponent{Type: "TIME", Price: jafirRound4(perMinuteToHourly(v)), AfterMinutes: graceThreshold(p.FromMinute, p.AddInfo...)})
		case "flatrate", "baseprice":
			comps = append(comps, model.PriceComponent{Type: "FLAT", Price: v})
		case "free":
			comps = append(comps, model.PriceComponent{Type: "ENERGY", Price: 0})
		default: // other -> skip
		}
	}
	return usableComponents(dedupeComponents(comps))
}

// maxPlausiblePerMinute is the highest €/min we believe a publisher means
// literally. Real blocking fees run up to about €1/min.
const maxPlausiblePerMinute = 3.0

// perMinuteToHourly converts a pricePerMinute value to our TIME component's
// €/hour. A value above maxPlausiblePerMinute is taken to be €/hour already:
// since 2026-12-16 EnBW publishes its €0.24/min blocking fee as
// pricePerMinute 14.40 (12.10 net), which literally read is €864/hour and made
// every EnBW session look absurdly expensive.
func perMinuteToHourly(v float64) float64 {
	if v > maxPlausiblePerMinute {
		return v
	}
	return v * 60
}

// graceThreshold returns the number of minutes after which a per-minute price
// starts to apply. AFIR has a structured field for it (timeBasedApplicability
// fromMinute, used by the Belgian NAP); the German NAP states it in prose
// instead, so free text is the fallback. 0 = charged from the start.
func graceThreshold(fromMinute int, texts ...string) int {
	if fromMinute > 0 {
		return fromMinute
	}
	return GraceMinutes(texts...)
}

// usableComponents cleans up a publisher's price list so it prices a session
// the way a driver would actually be billed. Two AFIR conventions need it:
//
//   - A per-minute schedule published as tiers ("€0/min up to N minutes, then
//     €X/min") arrives as several pricePerMinute prices. We carry one TIME
//     component with a grace threshold, which says exactly that, so the other
//     tiers are redundant — and harmful, because the pricing evaluator takes
//     the first TIME component it finds: whichever tier the publisher happened
//     to list first would win, either dropping the real fee or charging it from
//     minute zero. We keep the paid tier that starts earliest, since that is the
//     one a session of ordinary length runs into.
//   - A rate whose only content is a €0 flat fee (Eco-Movement publishes one for
//     ~700 Belgian points whose operator has not filed a tariff) is not a free
//     charger, it is a missing price. Pricing it at €0 would rank those points
//     as the cheapest chargers around. An explicitly zero ENERGY price — or the
//     AFIR "free" price type, which maps to one — IS a free-charging claim and
//     is kept.
//
// Returns nil when nothing priceable is left, which callers treat as "no tariff".
func usableComponents(comps []model.PriceComponent) []model.PriceComponent {
	keep := -1 // index of the paid TIME tier to keep
	for i, c := range comps {
		if c.Type != "TIME" || c.Price <= 0 {
			continue
		}
		if keep < 0 || c.AfterMinutes < comps[keep].AfterMinutes {
			keep = i
		}
	}
	out := make([]model.PriceComponent, 0, len(comps))
	priceable := false
	for i, c := range comps {
		if c.Type == "TIME" && keep >= 0 && i != keep {
			continue // another tier of the schedule the kept component describes
		}
		if c.Type == "ENERGY" || c.Price > 0 {
			priceable = true
		}
		out = append(out, c)
	}
	if !priceable {
		return nil
	}
	return out
}

// dedupeComponents drops exact-duplicate price components, preserving order.
// Some publishers repeat the same price across several priceGroupIndex values
// (EnergyVision emits pricePerKWh three times, pricePerMinute twice, each under
// a distinct index), which would otherwise flatten into a tariff that lists the
// same line several times. Identical (type, price, step) entries are redundant,
// so collapsing them is safe and yields one line per distinct price.
func dedupeComponents(comps []model.PriceComponent) []model.PriceComponent {
	if len(comps) < 2 {
		return comps
	}
	seen := make(map[model.PriceComponent]bool, len(comps))
	out := comps[:0]
	for _, c := range comps {
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// pickRate selects the preferred EnergyRate from a refillPoint (or its station
// / site). It prefers an ad-hoc rate; otherwise it falls back to the first one.
func pickRate(rates []afirRate) (afirRate, bool) {
	if len(rates) == 0 {
		return afirRate{}, false
	}
	for _, r := range rates {
		if r.isAdHoc() {
			return r, true
		}
	}
	return rates[0], true
}

// buildTariff builds a single-element Tariff from a rate. Returns false when the
// rate yields no usable price components.
func buildTariff(ocpiID string, r afirRate, country string) (model.Tariff, bool) {
	comps := priceComponents(r.Prices, country)
	if len(comps) == 0 {
		return model.Tariff{}, false
	}
	cur := r.Currency
	if cur == "" {
		cur = "EUR"
	}
	return model.Tariff{
		OCPIID:   ocpiID,
		Currency: cur,
		Elements: []model.TariffElement{{PriceComponents: comps}},
	}, true
}

// ParseAFIRStatic parses an EnergyInfrastructureTablePublication into connectors
// + ad-hoc tariffs. Each connector's TariffID is set to a stable key (use the
// refillPoint id) and that key exists in the returned tariff map when the
// refillPoint had an ad-hoc EnergyRate. ConnectorID counts the refillPoint's
// connectors from "1".
func ParseAFIRStatic(cpoID string, data []byte) ([]model.Connector, map[string]model.Tariff, error) {
	return ReadAFIRStatic(cpoID, bytes.NewReader(data))
}

// ReadAFIRStatic is ParseAFIRStatic reading one site at a time from r, so
// neither the document nor its element tree is held in memory (Mobi.E's table is
// 187 MB).
func ReadAFIRStatic(cpoID string, r io.Reader) ([]model.Connector, map[string]model.Tariff, error) {
	tariffs := map[string]model.Tariff{}
	var conns []model.Connector
	err := walkAFIR(r, func(dec *xml.Decoder, el xml.StartElement, path []string, country string) (bool, error) {
		if !pathIs(path, "energyInfrastructureTable", "energyInfrastructureSite") {
			return false, nil
		}
		var s afirSite
		if err := dec.DecodeElement(&s, &el); err != nil {
			return true, err
		}
		conns = appendSite(conns, tariffs, s, cpoID, country)
		return true, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("decode afir static: %w", err)
	}
	return conns, tariffs, nil
}

// walkAFIR reads a publication element by element. For every element at or
// below the publication level it calls visit with the element's path under the
// publication (local names, itself last) and the publisher's country; visit
// returns true when it consumed the element. The publication is the document
// root or its <payload> child.
func walkAFIR(r io.Reader, visit func(dec *xml.Decoder, el xml.StartElement, path []string, country string) (bool, error)) error {
	dec := xml.NewDecoder(r)
	var path []string // open elements, root first
	country := ""
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF { // no root element at all; truncation is a syntax error
				return io.ErrUnexpectedEOF
			}
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			path = append(path, t.Name.Local)
			if len(path) == 1 {
				continue
			}
			rel := path[1:]
			if rel[0] == "payload" {
				rel = rel[1:]
			}
			if len(rel) == 0 {
				continue
			}
			if pathIs(rel, "publicationCreator") {
				var c afirCreatorXML
				if err := dec.DecodeElement(&c, &t); err != nil {
					return err
				}
				if country == "" {
					country = c.Country
				}
				path = path[:len(path)-1]
				continue
			}
			used, err := visit(dec, t, rel, country)
			if err != nil {
				return err
			}
			if used { // its end tag is gone too
				path = path[:len(path)-1]
			}
		case xml.EndElement:
			path = path[:len(path)-1]
			if len(path) == 0 {
				return nil
			}
		}
	}
}

func pathIs(path []string, want ...string) bool { return slices.Equal(path, want) }

// buildStaticConnectors turns a parsed table publication into connectors + the
// ad-hoc tariff map (keyed by refillPoint id == each connector's TariffID).
func buildStaticConnectors(pub afirStaticPub, cpoID string) ([]model.Connector, map[string]model.Tariff) {
	tariffs := map[string]model.Tariff{}
	var conns []model.Connector
	for _, s := range pub.allSites() {
		conns = appendSite(conns, tariffs, s, cpoID, pub.creator().Country)
	}
	return conns, tariffs
}

// appendSite adds one site's connectors to conns and their tariffs to tariffs.
func appendSite(conns []model.Connector, tariffs map[string]model.Tariff, s afirSite, cpoID, country string) []model.Connector {
	for _, st := range s.Stations {
		for _, rp := range st.RefillPoints {
			addr := s.street()
			if addr == "" {
				addr = address(site{PostalCode: s.postcode(), City: s.city()})
			}
			// Pricing may sit on the refillPoint (directly or under
			// energyProduct), its station, or its site.
			rates := rp.rates()
			if len(rates) == 0 {
				rates = st.rates()
			}
			if len(rates) == 0 {
				rates = s.rates()
			}
			tariffID := ""
			if r, ok := pickRate(rates); ok {
				if t, ok := buildTariff(rp.ID, r, country); ok {
					tariffs[rp.ID] = t
					tariffID = rp.ID
				}
			}
			for i, c := range orOne(rp.Connectors) {
				conns = append(conns, model.Connector{
					CPOID:       cpoID,
					EVSEUID:     rp.ID,
					ConnectorID: strconv.Itoa(i + 1),
					Lat:         s.lat(),
					Lon:         s.lon(),
					PowerKW:     round1(c.MaxPowerW / 1000),
					PlugType:    mapPlug(c.ConnectorType),
					CurrentType: afirCurrentType(c.ConnectorType, c.ChargingMode),
					Name:        name(site{Name: s.Name, Operator: s.operator()}),
					Address:     addr,
					PostalCode:  s.postcode(),
					City:        s.city(),
					TariffID:    tariffID,
				})
			}
		}
	}
	return conns
}

// AFIRStatus is one refill point's live state.
type AFIRStatus struct {
	Status string        // mapped to our EVSE status vocabulary
	Tariff *model.Tariff // non-nil if a live price update was present
	// PriceWithdrawn: a price update WAS published but prices nothing (see
	// AFIRStatusUpdate.PriceWithdrawn in the JSON reader).
	PriceWithdrawn bool
}

// ParseAFIRStatus parses an EnergyInfrastructureStatusPublication into a map
// keyed by refillPoint id (the reference id).
func ParseAFIRStatus(data []byte) (map[string]AFIRStatus, error) {
	return ReadAFIRStatus(bytes.NewReader(data))
}

// ReadAFIRStatus is ParseAFIRStatus reading one station at a time from r, so
// neither the document nor its element tree is held in memory (E-Control's
// publication is ~92 MB, read every 10 minutes).
func ReadAFIRStatus(r io.Reader) (map[string]AFIRStatus, error) {
	out := map[string]AFIRStatus{}
	err := walkAFIR(r, func(dec *xml.Decoder, el xml.StartElement, path []string, country string) (bool, error) {
		if !pathIs(path, "energyInfrastructureStatus", "energyInfrastructureStationStatus") &&
			!pathIs(path, "energyInfrastructureSiteStatus", "energyInfrastructureStationStatus") {
			return false, nil
		}
		var st afirStationStatus
		if err := dec.DecodeElement(&st, &el); err != nil {
			return true, err
		}
		st.each(country, func(id, status string, tariff *model.Tariff, ratesPublished bool) {
			out[id] = AFIRStatus{Status: status, Tariff: tariff, PriceWithdrawn: ratesPublished && tariff == nil}
		})
		return true, nil
	})
	if err != nil {
		return nil, fmt.Errorf("decode afir status: %w", err)
	}
	return out, nil
}

// each walks every refill point status in the publication.
func (p afirStatusPub) each(fn func(id, status string, tariff *model.Tariff, ratesPublished bool)) {
	for _, st := range p.allStations() {
		st.each(p.creator().Country, fn)
	}
}

// each walks a station's refill point statuses, resolving the price update per
// refill point: its own energyRateUpdate wins, else the station's (EnergyVision
// publishes station-level updates only).
func (st afirStationStatus) each(country string, fn func(id, status string, tariff *model.Tariff, ratesPublished bool)) {
	for _, rps := range st.RefillPoints {
		id := rps.refID()
		if id == "" {
			continue
		}
		rates, curr := rps.UpdateRates, rps.UpdateCurr
		if len(rates) == 0 {
			rates, curr = st.UpdateRates, st.UpdateCurr
		}
		var tariff *model.Tariff
		switch {
		case len(rates) > 0:
			if t, ok := buildTariff(id, afirRate{Currency: curr, Prices: rates}, country); ok {
				tariff = &t
			}
		case len(rps.MixRates) > 0: // Mobi.E pricingPolicy encoding
			if comps := mixComponents(rps.MixRates); len(comps) > 0 {
				tariff = &model.Tariff{
					OCPIID:   id,
					Currency: mixCurrency(rps.MixRates),
					Elements: []model.TariffElement{{PriceComponents: comps}},
				}
			}
		}
		fn(id, statusVocab(rps.Status), tariff, len(rates) > 0 || len(rps.MixRates) > 0)
	}
}

// ParseAFIR decodes one Mobilithek AFIR push regardless of encoding: DATEX II
// XML (e.g. LISY / municipal aggregators, e-clearing brokers) or the JSON
// encoding (GP JOULE, …). It returns the same AFIRDoc the JSON path produces,
// so the ingest is identical. Matching is namespace-agnostic.
func ParseAFIR(data []byte) (*AFIRDoc, error) {
	t := bytes.TrimPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte{0xEF, 0xBB, 0xBF})
	t = bytes.TrimLeft(t, " \t\r\n")
	if len(t) > 0 && t[0] == '<' {
		return parseAFIRXML(data)
	}
	return ParseAFIRJSON(data)
}

// parseAFIRXML handles the DATEX II XML encoding of the AFIR profile, reusing
// the same struct definitions as the consumer-pull feed.
func parseAFIRXML(data []byte) (*AFIRDoc, error) {
	doc := &AFIRDoc{Tariffs: map[string]model.Tariff{}}
	switch {
	case bytes.Contains(data, []byte("EnergyInfrastructureStatusPublication")):
		var pub afirStatusPub
		if err := xml.Unmarshal(data, &pub); err != nil {
			return nil, fmt.Errorf("decode afir xml status: %w", err)
		}
		doc.Kind = "status"
		doc.Creator = AFIRCreator{Country: pub.creator().Country, NationalIdentifier: pub.creator().NationalIdentifier}
		pub.each(func(id, status string, tariff *model.Tariff, ratesPublished bool) {
			doc.Statuses = append(doc.Statuses, AFIRStatusUpdate{
				EVSEUID: id, Status: status, Tariff: tariff,
				PriceWithdrawn: ratesPublished && tariff == nil,
			})
		})
	case bytes.Contains(data, []byte("EnergyInfrastructureTablePublication")):
		var pub afirStaticPub
		if err := xml.Unmarshal(data, &pub); err != nil {
			return nil, fmt.Errorf("decode afir xml table: %w", err)
		}
		doc.Kind = "table"
		doc.Creator = AFIRCreator{Country: pub.creator().Country, NationalIdentifier: pub.creator().NationalIdentifier}
		for _, s := range pub.allSites() {
			if s.Operator != "" {
				doc.Operator = s.Operator
				break
			}
		}
		doc.Connectors, doc.Tariffs = buildStaticConnectors(pub, "")
	}
	return doc, nil
}
