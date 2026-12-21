package econtrol

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/appmire/charging/internal/model"
)

// The /search endpoint returns the stations nearest to a point, each with all
// its points (status and price included). It ignores its radius and any paging
// parameter and always answers the searchCap nearest stations, so it is not a
// bulk export by itself. Tiling makes it one: a cell is queried at its centre,
// and when the farthest station returned still lies inside the cell's
// circumscribed circle the cell may hold more than the cap, so it is split in
// four. Measured on the live register, Austria takes ~1,100 searches (75 s)
// against ~15,800 requests for the operator → station → point walk, with the
// same points.
//
// The walk stays the authoritative full pass (it alone sees the register's
// operator tree, and it drives retirement); search serves availability.

const (
	searchCap = 100
	// minCellDeg stops splitting where more than searchCap stations share a
	// spot (~200 m); the cell then keeps what one search returned.
	minCellDeg = 0.002
	// searchAttempts retries one cell: a single lost cell would leave a hole in
	// the status picture, so a cell that keeps failing fails the pass.
	searchAttempts = 3
)

// Bounds is a lat/lon rectangle.
type Bounds struct{ South, West, North, East float64 }

// countryBounds are the rectangles search tiles per country. Only countries
// listed here can be searched; the others use the walk.
var countryBounds = map[string]Bounds{
	"AT": {South: 46.35, West: 9.5, North: 49.05, East: 17.2},
}

// CanSearch reports whether a country's points can be read through search.
func CanSearch(country string) bool {
	_, ok := countryBounds[strings.ToUpper(country)]
	return ok
}

type searchLocation struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type searchPoint struct {
	pointJSON
	Location *searchLocation `json:"location"`
}

type searchStation struct {
	stationJSON
	CountryID  string          `json:"countryId"`
	OperatorID string          `json:"operatorId"`
	Location   *searchLocation `json:"location"`
	Distance   float64         `json:"distance"` // km from the search centre
	Points     []searchPoint   `json:"points"`
}

// leafCache keeps the cells the last tiling ended with, per base URL and
// country, so later passes start from them instead of re-splitting from the
// coarse grid (they still split further where a cell has filled up).
var (
	leafMu    sync.Mutex
	leafCache = map[string][]Bounds{}
)

// SearchPoints reads every active point of a country through tiled searches
// and maps them like Points does.
func (c *Client) SearchPoints(ctx context.Context, cpoID, country string) ([]model.Connector, map[string]model.Tariff, error) {
	country = strings.ToUpper(country)
	b, ok := countryBounds[country]
	if !ok {
		return nil, nil, fmt.Errorf("search: no bounds for %s", country)
	}
	key := c.Base + "|" + country
	leafMu.Lock()
	cells := append([]Bounds(nil), leafCache[key]...)
	leafMu.Unlock()
	if len(cells) == 0 {
		cells = grid(b, 0.5)
	}

	stations := map[string]searchStation{}
	var leaves []Bounds
	var mu sync.Mutex
	for len(cells) > 0 {
		var next []Bounds
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(c.concurrency())
		for _, cell := range cells {
			cell := cell
			g.Go(func() error {
				res, err := c.searchCell(gctx, cell)
				if err != nil {
					return fmt.Errorf("search cell %v: %w", cell, err)
				}
				mu.Lock()
				defer mu.Unlock()
				for _, st := range res {
					stations[st.OperatorID+"|"+st.StationID] = st
				}
				if needsSplit(cell, res) {
					next = append(next, split(cell)...)
				} else {
					leaves = append(leaves, cell)
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, nil, err
		}
		cells = next
	}
	leafMu.Lock()
	leafCache[key] = leaves
	leafMu.Unlock()

	conns := make([]model.Connector, 0, len(stations)*3)
	tariffs := map[string]model.Tariff{}
	for _, st := range stations {
		if !strings.EqualFold(st.CountryID, country) {
			continue // the nearest stations to a border cell include the neighbours'
		}
		if st.StationStatus != "" && !strings.EqualFold(st.StationStatus, "ACTIVE") {
			continue
		}
		sj := st.stationJSON
		if st.Location != nil && sj.Latitude == 0 && sj.Longitude == 0 {
			sj.Latitude, sj.Longitude = st.Location.Lat, st.Location.Lon
		}
		for _, sp := range st.Points {
			p := sp.pointJSON
			if sp.Location != nil && p.Latitude == nil && p.Longitude == nil {
				lat, lon := sp.Location.Lat, sp.Location.Lon
				p.Latitude, p.Longitude = &lat, &lon
			}
			conn, tariff, hasTariff := mapPoint(cpoID, sj, p)
			if conn == nil {
				continue
			}
			if hasTariff {
				tariffs[conn.TariffID] = tariff
			}
			conns = append(conns, *conn)
		}
	}
	return conns, tariffs, nil
}

func (c *Client) searchCell(ctx context.Context, cell Bounds) ([]searchStation, error) {
	lat, lon := (cell.South+cell.North)/2, (cell.West+cell.East)/2
	q := url.Values{}
	q.Set("latitude", strconv.FormatFloat(lat, 'f', 5, 64))
	q.Set("longitude", strconv.FormatFloat(lon, 'f', 5, 64))
	// Ignored by the API today; sent so that a future server honouring it
	// still returns at least the whole cell.
	q.Set("radius", strconv.FormatFloat(cellRadiusKm(cell), 'f', 3, 64))
	var err error
	for attempt := 0; attempt < searchAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		var res []searchStation
		if err = c.get(ctx, "/search?"+q.Encode(), &res); err == nil {
			return res, nil
		}
	}
	return nil, err
}

// needsSplit reports whether a cell may hold stations the search did not
// return: the answer is full and its farthest station is still within reach of
// the cell's corners.
func needsSplit(cell Bounds, res []searchStation) bool {
	if len(res) < searchCap {
		return false
	}
	if cell.North-cell.South < minCellDeg {
		return false
	}
	far := 0.0
	for _, st := range res {
		far = math.Max(far, st.Distance)
	}
	return far < cellRadiusKm(cell)
}

func split(b Bounds) []Bounds {
	mLat, mLon := (b.South+b.North)/2, (b.West+b.East)/2
	return []Bounds{
		{b.South, b.West, mLat, mLon},
		{b.South, mLon, mLat, b.East},
		{mLat, b.West, b.North, mLon},
		{mLat, mLon, b.North, b.East},
	}
}

func grid(b Bounds, step float64) []Bounds {
	var out []Bounds
	for s := b.South; s < b.North; s += step {
		for w := b.West; w < b.East; w += step {
			out = append(out, Bounds{s, w, math.Min(s+step, b.North), math.Min(w+step, b.East)})
		}
	}
	return out
}

// cellRadiusKm is half the cell's diagonal: the radius of the circle around its
// centre that contains the whole cell.
func cellRadiusKm(b Bounds) float64 {
	return haversineKm(b.South, b.West, b.North, b.East) / 2
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	const p = math.Pi / 180
	a := math.Pow(math.Sin((lat2-lat1)*p/2), 2) +
		math.Cos(lat1*p)*math.Cos(lat2*p)*math.Pow(math.Sin((lon2-lon1)*p/2), 2)
	return 12742 * math.Asin(math.Sqrt(a))
}
