// Package antwerpen reads the City of Antwerp's "oplaadplaatsen" layer (its open
// ArcGIS geodata portal, listed on transportdata.be) into the canonical model.
//
// The layer is LOCATION-ONLY: address, plug and AC/DC, but no power, no price
// and no live status. It is treated as a register like bnetza/irve, so a point
// is hidden wherever a richer source covers the same spot. In practice that
// keeps what nobody else publishes: mostly chargers in city car parks
// (Nationale Bank, Kooldok, Opera, ...), while the on-street points (Total,
// Blue Corner, ...) are already known from their operators' own feeds.
package antwerpen

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/appmire/charging/internal/model"
)

const pageSize = 1000

type attributes struct {
	ObjectID  int64  `json:"OBJECTID"`
	Street    string `json:"Straatnaam"`
	Number    string `json:"Huisnummer"`
	Postcode  string `json:"Postcode"`
	Type      string `json:"Type"`
	StartDate string `json:"Start_Date"`
	EndDate   string `json:"End_Date"`
	GISID     string `json:"GISID"`
	Operator  string `json:"Exploitant"`
	ACDC      string `json:"AC_DC"`
	Name      string `json:"NAAM"`
	Remark    string `json:"Opmerking"` // the car park, for points inside one
}

type feature struct {
	Attributes attributes `json:"attributes"`
	Geometry   struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	} `json:"geometry"`
}

type page struct {
	Features []feature `json:"features"`
	Error    *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Fetch pages through the layer. url is the MapServer layer URL (ending in
// /MapServer/<n>); token is unused (open data).
func Fetch(ctx context.Context, cpoID, layerURL, token string) ([]model.Connector, map[string]model.Tariff, error) {
	_ = token
	client := &http.Client{Timeout: 90 * time.Second}
	var all []feature
	for offset := 0; ; offset += pageSize {
		q := url.Values{
			"where":             {"1=1"},
			"outFields":         {"*"},
			"outSR":             {"4326"},
			"f":                 {"json"},
			"orderByFields":     {"OBJECTID"},
			"resultOffset":      {strconv.Itoa(offset)},
			"resultRecordCount": {strconv.Itoa(pageSize)},
		}
		p, err := get(ctx, client, strings.TrimRight(layerURL, "/")+"/query?"+q.Encode())
		if err != nil {
			return nil, nil, fmt.Errorf("antwerpen page %d: %w", offset, err)
		}
		all = append(all, p.Features...)
		if len(p.Features) < pageSize {
			break
		}
	}
	conns := Parse(cpoID, all, time.Now())
	if len(conns) == 0 {
		return nil, nil, fmt.Errorf("antwerpen: no charging points (layer changed?)")
	}
	return conns, map[string]model.Tariff{}, nil
}

func get(ctx context.Context, client *http.Client, u string) (page, error) {
	var p page
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return p, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return p, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p, fmt.Errorf("http %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&p); err != nil {
		return p, err
	}
	if p.Error != nil {
		return p, fmt.Errorf("arcgis: %s", p.Error.Message)
	}
	return p, nil
}

// Parse maps the layer's features to connectors, one per point. Points whose
// start date lies after now, or whose end date has passed, are left out.
func Parse(cpoID string, feats []feature, now time.Time) []model.Connector {
	today := now.Format("2006-01-02")
	sort.Slice(feats, func(i, j int) bool { return feats[i].Attributes.ObjectID < feats[j].Attributes.ObjectID })
	seen := map[string]int{}
	var out []model.Connector
	for _, f := range feats {
		a := f.Attributes
		lat, lon := f.Geometry.Y, f.Geometry.X
		if lat == 0 || lon == 0 {
			continue
		}
		if day(a.StartDate) > today || (a.EndDate != "" && day(a.EndDate) <= today) {
			continue
		}
		plug, current := plugOf(a.Type, a.ACDC)
		id := evseID(a.GISID, lat, lon)
		seen[id]++
		if n := seen[id]; n > 1 {
			id += "-" + strconv.Itoa(n)
		}
		out = append(out, model.Connector{
			CPOID:       cpoID,
			EVSEUID:     id,
			ConnectorID: "1",
			Lat:         lat,
			Lon:         lon,
			PlugType:    plug,
			CurrentType: current,
			Name:        name(a),
			Address:     strings.Join(strings.Fields(a.Street+" "+a.Number), " "),
			PostalCode:  a.Postcode,
			City:        "Antwerpen",
		})
	}
	return out
}

func day(s string) string {
	if len(s) >= 10 {
		return s[:10]
	}
	return s
}

// evseID keeps the operator's EVSE id for on-street points
// ("EVChargingStation:BE*TCB*E100004*2"). Car-park ids (OPLAADPT_n) repeat
// across car parks and some rows have none, so those are keyed by id plus
// position.
func evseID(gisID string, lat, lon float64) string {
	if kind, id, ok := strings.Cut(gisID, ":"); ok && kind == "EVChargingStation" && id != "" {
		return id
	}
	h := fnv.New32a()
	fmt.Fprintf(h, "%.6f,%.6f", lat, lon)
	base := "ANTW"
	if gisID != "" {
		base += "-" + gisID
	}
	return fmt.Sprintf("%s-%08x", base, h.Sum32())
}

// plugOf maps the layer's plug and current. A point without a plug type gets
// the Belgian public standard: a Type 2 socket for AC, CCS for DC.
func plugOf(typ, acdc string) (string, string) {
	current := model.CurrentAC
	if strings.EqualFold(acdc, "DC") {
		current = model.CurrentDC
	}
	switch strings.ToUpper(strings.TrimSpace(typ)) {
	case "CCS/SAE", "CCS":
		return "IEC_62196_T2_COMBO", model.CurrentDC
	case "CHADEMO":
		return "CHADEMO", model.CurrentDC
	case "TYPE2":
		return "IEC_62196_T2", current
	}
	if current == model.CurrentDC {
		return "IEC_62196_T2_COMBO", current
	}
	return "IEC_62196_T2", current
}

func name(a attributes) string {
	place := strings.TrimSpace(a.Remark)
	if place == "" {
		place = strings.Join(strings.Fields(a.Name), " ")
	}
	op := strings.TrimSpace(a.Operator)
	if op == "" {
		op = "Stad Antwerpen"
	}
	return op + " · " + place
}
