// Package sfoe reads Switzerland's national charging data (SFOE,
// ich-tanke-strom.ch / recharge-my-car.ch) from its OCPI-based read API,
// which replaced the OICP files on data.geo.admin.ch in December 2026.
//
//	{base}locations   OCPI 2.2/2.3 locations, paged (offset/limit ≤ 1000)
//	{base}tariffs     OCPI tariffs, paged; prices are net with a vat %
//	{base}status?date_from=…&limit=…   EVSE statuses received since date_from
//
// Docs: github.com/SFOE/ichtankestrom_Documentation ("How to query
// ich-tanke-strom"). Public, no key; 2000 requests per 5 minutes per IP.
//
// The status inside /locations is the CPO's master-data value and goes stale
// (weeks old); live availability comes only from /status. That endpoint has no
// offset and returns at most 5000 records ordered by arrival, so a Feed keeps
// the latest status per EVSE in memory: a cold start walks forward from the
// beginning, after which each pass asks only for what arrived since the last.
// An EVSE that never reported a status reads as UNKNOWN rather than the stale
// master-data value.
package sfoe

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/normalize"
	"github.com/appmire/charging/internal/ocpi"
)

const (
	pageLimit   = 1000 // locations / tariffs maximum
	statusLimit = 5000 // status maximum
	// staticTTL is how long locations (identity, plugs, power) are reused
	// between availability passes; SFOE refreshes them a few times a day.
	staticTTL = time.Hour
	// statusOverlap re-asks for a little before the last pass, so a record
	// that arrived while we were reading is never missed.
	statusOverlap = 2 * time.Minute
	// statusStep is how far the walk moves over a page that shows no progress.
	statusStep = time.Minute
	// maxStatusPages bounds one status walk (the cold start needs a few).
	maxStatusPages = 60
)

// Feed is one SFOE API endpoint's reader. Use For to share one per base URL
// within a process, so the status map survives between passes.
type Feed struct {
	base string
	http *http.Client

	mu        sync.Mutex
	locs      []locWire
	locsAt    time.Time
	evseOf    map[string]string // "party|uid" -> our EVSE id (evse_id, else uid)
	status    map[string]statusRec
	since     time.Time // status read up to here (arrival time, our clock)
	bootstrap bool      // the walk from the beginning has started; since is valid
}

// locWire is an OCPI location with the party id SFOE carries (ids are unique
// only per country + party).
type locWire struct {
	ocpi.Location
	PartyID string `json:"party_id"`
}

// bootstrapFrom is where a cold start begins its status walk.
var bootstrapFrom = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

type statusRec struct {
	Status      string
	LastUpdated time.Time
}

var (
	feedsMu sync.Mutex
	feeds   = map[string]*Feed{}
)

// For returns the process-wide Feed for base.
func For(base string) *Feed {
	base = strings.TrimRight(base, "/") + "/"
	feedsMu.Lock()
	defer feedsMu.Unlock()
	if f := feeds[base]; f != nil {
		return f
	}
	f := New(base, &http.Client{Timeout: 120 * time.Second})
	feeds[base] = f
	return f
}

// New makes an unshared Feed (tests use it with an httptest server).
func New(base string, client *http.Client) *Feed {
	return &Feed{base: strings.TrimRight(base, "/") + "/", http: client, status: map[string]statusRec{}}
}

// Availability returns every connector with its live status.
func (f *Feed) Availability(ctx context.Context, cpoID string) ([]model.Connector, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refreshLocations(ctx, false); err != nil {
		return nil, err
	}
	if err := f.refreshStatus(ctx); err != nil {
		return nil, err
	}
	return f.connectors(cpoID, nil).Connectors, nil
}

// Full returns connectors (fresh locations, live status) and tariffs.
func (f *Feed) Full(ctx context.Context, cpoID string) ([]model.Connector, map[string]model.Tariff, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.refreshLocations(ctx, true); err != nil {
		return nil, nil, err
	}
	if err := f.refreshStatus(ctx); err != nil {
		return nil, nil, err
	}
	tars, err := f.tariffs(ctx)
	if err != nil {
		return nil, nil, err
	}
	r := f.connectors(cpoID, tars)
	return r.Connectors, r.Tariffs, nil
}

// connectors normalizes the cached locations with the live status overlaid.
func (f *Feed) connectors(cpoID string, tars []ocpi.Tariff) normalize.Result {
	locs := make([]ocpi.Location, len(f.locs))
	for i, l := range f.locs {
		evses := make([]ocpi.EVSE, len(l.EVSEs))
		for j, e := range l.EVSEs {
			key := l.PartyID + "|" + e.UID
			if id := f.evseOf[key]; id != "" {
				e.UID = id
			}
			if s, ok := f.status[key]; ok {
				e.Status = s.Status
			} else {
				e.Status = "UNKNOWN" // master-data status is stale; no live report yet
			}
			evses[j] = e
		}
		loc := l.Location
		loc.EVSEs = evses
		locs[i] = loc
	}
	return normalize.FromOCPI(cpoID, locs, tars)
}

func (f *Feed) refreshLocations(ctx context.Context, force bool) error {
	if !force && len(f.locs) > 0 && time.Since(f.locsAt) < staticTTL {
		return nil
	}
	locs, err := fetchAll[locWire](ctx, f, "locations")
	if err != nil {
		return fmt.Errorf("sfoe locations: %w", err)
	}
	if len(locs) == 0 {
		return fmt.Errorf("sfoe locations: empty response")
	}
	evseOf := make(map[string]string, len(locs)*3)
	for _, l := range locs {
		for _, e := range l.EVSEs {
			id := e.EVSEID
			if id == "" {
				id = e.UID
			}
			evseOf[l.PartyID+"|"+e.UID] = id
		}
	}
	f.locs, f.locsAt, f.evseOf = locs, time.Now(), evseOf
	return nil
}

// refreshStatus folds in every status received since the last read (or, on a
// cold start, since the beginning).
//
// The endpoint selects by arrival but does not say when a record arrived, so the
// walk moves on by the newest last_updated it has seen, which is never later
// than the arrival unless the operator's clock is ahead. A timestamp in the
// future is therefore read as "now", and never moves the walk: it would skip
// everything in between, for good.
//
// since only reaches the present once a short page was read. A walk that runs
// out of pages leaves it where it stopped, for the next pass to continue.
func (f *Feed) refreshStatus(ctx context.Context) error {
	from := bootstrapFrom
	if f.bootstrap {
		from = f.since.Add(-statusOverlap)
	}
	started := time.Now()
	for page := 0; page < maxStatusPages; page++ {
		recs, err := f.statusPage(ctx, from)
		if err != nil {
			return fmt.Errorf("sfoe status: %w", err)
		}
		newest := from
		for _, r := range recs {
			at, ok := parseTime(r.LastUpdated)
			if !ok || at.After(started) {
				at = started
			} else if at.After(newest) {
				newest = at
			}
			key := r.PartyID + "|" + r.EVSEUID
			if cur, ok := f.status[key]; !ok || !at.Before(cur.LastUpdated) {
				f.status[key] = statusRec{Status: r.Status, LastUpdated: at}
			}
		}
		if len(recs) < statusLimit { // a short page is the end
			f.since, f.bootstrap = started, true
			return nil
		}
		if !newest.After(from) {
			// A full page of records that all changed before from, e.g. an
			// operator resending old statuses. Nothing in it says how far it
			// reached, so step over it.
			newest = from.Add(statusStep)
			slog.Warn("sfoe status: page without a newer timestamp, stepping on", "from", from)
			if newest.After(started) {
				newest = started
			}
		}
		from = newest
		f.since, f.bootstrap = from.Add(statusOverlap), true
	}
	return nil
}

// parseTime reads an OCPI timestamp; without a zone designator it is UTC.
func parseTime(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type statusWire struct {
	PartyID     string `json:"party_id"`
	EVSEUID     string `json:"evse_uid"`
	Status      string `json:"status"`
	LastUpdated string `json:"last_updated"`
}

func (f *Feed) statusPage(ctx context.Context, from time.Time) ([]statusWire, error) {
	q := url.Values{"date_from": {from.UTC().Format(time.RFC3339Nano)}, "limit": {strconv.Itoa(statusLimit)}}
	body, _, err := f.get(ctx, f.base+"status?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var env ocpi.Envelope[statusWire]
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if env.StatusCode != 0 && env.StatusCode != ocpi.StatusSuccess {
		return nil, fmt.Errorf("ocpi status %d: %s", env.StatusCode, env.StatusMsg)
	}
	return env.Data, nil
}

// tariffWire is an OCPI tariff with the fields SFOE adds for VAT.
type tariffWire struct {
	ID          string    `json:"id"`
	Type        string    `json:"type"`
	Currency    string    `json:"currency"`
	TaxIncluded string    `json:"tax_included"` // "YES" | "NO" | "N/A"
	LastUpdated time.Time `json:"last_updated"`
	Elements    []struct {
		PriceComponents []struct {
			Type     string   `json:"type"`
			Price    float64  `json:"price"`
			VAT      *float64 `json:"vat"`
			StepSize int      `json:"step_size"`
		} `json:"price_components"`
		Restrictions *ocpi.TariffRestrictions `json:"restrictions,omitempty"`
	} `json:"elements"`
}

func (f *Feed) tariffs(ctx context.Context) ([]ocpi.Tariff, error) {
	wire, err := fetchAll[tariffWire](ctx, f, "tariffs")
	if err != nil {
		return nil, fmt.Errorf("sfoe tariffs: %w", err)
	}
	out := make([]ocpi.Tariff, 0, len(wire))
	for _, w := range wire {
		out = append(out, grossTariff(w))
	}
	return out, nil
}

// grossTariff converts to the OCPI tariff our normalizer reads, adding the
// stated VAT to net prices: we show what a driver pays.
func grossTariff(w tariffWire) ocpi.Tariff {
	t := ocpi.Tariff{ID: w.ID, Type: w.Type, Currency: w.Currency, LastUpdated: w.LastUpdated}
	net := strings.EqualFold(w.TaxIncluded, "NO")
	for _, el := range w.Elements {
		e := ocpi.TariffElement{Restrictions: el.Restrictions}
		for _, pc := range el.PriceComponents {
			price := pc.Price
			if net && pc.VAT != nil {
				price = math.Round(price*(1+*pc.VAT/100)*1e6) / 1e6
			}
			e.PriceComponents = append(e.PriceComponents, ocpi.PriceComponent{Type: pc.Type, Price: price, StepSize: pc.StepSize})
		}
		t.Elements = append(t.Elements, e)
	}
	return t
}

// fetchAll pages a list module with offset/limit until a short page or
// X-Total-Count is reached.
func fetchAll[T any](ctx context.Context, f *Feed, module string) ([]T, error) {
	var out []T
	for offset := 0; ; {
		q := url.Values{"offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(pageLimit)}}
		body, hdr, err := f.get(ctx, f.base+module+"?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("offset %d: %w", offset, err)
		}
		env, err := ocpi.Unmarshal[ocpi.Envelope[T]](body)
		if err != nil {
			return nil, fmt.Errorf("offset %d: decode: %w", offset, err)
		}
		if env.StatusCode != 0 && env.StatusCode != ocpi.StatusSuccess {
			return nil, fmt.Errorf("offset %d: ocpi status %d: %s", offset, env.StatusCode, env.StatusMsg)
		}
		out = append(out, env.Data...)
		offset += len(env.Data)
		total, terr := strconv.Atoi(hdr.Get("X-Total-Count"))
		if len(env.Data) == 0 && terr == nil && offset < total {
			return nil, ocpi.ShortListError(module, offset, total)
		}
		if len(env.Data) == 0 || (terr == nil && offset >= total) || (terr != nil && len(env.Data) < pageLimit) {
			return out, nil
		}
	}
}

func (f *Feed) get(ctx context.Context, u string) ([]byte, http.Header, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := f.http.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		resp.Body.Close()
		switch {
		case rerr != nil:
			lastErr = rerr
			continue
		case resp.StatusCode == http.StatusForbidden:
			// The WAF answers a rate-limit breach with a bare 403; retrying
			// immediately only extends it.
			return nil, nil, fmt.Errorf("http 403 (rate limited?)")
		case resp.StatusCode >= 500:
			lastErr = fmt.Errorf("http %d", resp.StatusCode)
			continue
		case resp.StatusCode != http.StatusOK:
			return nil, nil, fmt.Errorf("http %d", resp.StatusCode)
		}
		return body, resp.Header, nil
	}
	return nil, nil, lastErr
}
