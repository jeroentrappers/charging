package store

import (
	"testing"
	"time"

	"github.com/appmire/charging/internal/model"
	"github.com/appmire/charging/internal/testdb"
)

func names(rows []ChargerListRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	return out
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestChargerList(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const cpo = "list-test"
	if err := s.SeedCPO(ctx, CPO{ID: cpo, Name: "Sunny Operator", OCPIBaseURL: "https://example.invalid", SourceType: "ocpi", Country: "BE"}); err != nil {
		t.Fatal(err)
	}
	resetCPO(t, s, cpo)
	defer resetCPO(t, s, cpo) // other tests count every tariff in the database
	add := func(name, city string, price *float64) {
		id, err := s.UpsertCharger(ctx, model.Connector{CPOID: cpo, EVSEUID: "E-" + name, ConnectorID: "1", Name: name, City: city, Lat: 51, Lon: 4, PowerKW: 11})
		if err != nil {
			t.Fatal(err)
		}
		if price != nil {
			if err := s.ReplaceTariff(ctx, id, TariffWrite{Hash: name, Components: []byte(`{}`), Comparable: price, Currency: "EUR"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	p := func(v float64) *float64 { return &v }
	add("cheap", "Gent", p(10))
	add("none", "Gent", nil)
	add("dear", "100%_town", p(30))
	add("mid", "Brugge", p(20))

	list := func(q ChargerListQuery) []string {
		t.Helper()
		q.Source = cpo
		rows, err := s.ChargerListPage(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return names(rows)
	}
	for _, c := range []struct {
		what string
		q    ChargerListQuery
		want []string
	}{
		{"price ascending", ChargerListQuery{Sort: ChargerListColPrice}, []string{"cheap", "mid", "dear", "none"}},
		{"price descending keeps unpriced last", ChargerListQuery{Sort: ChargerListColPrice, Desc: true}, []string{"dear", "mid", "cheap", "none"}},
		{"page within the priced", ChargerListQuery{Sort: ChargerListColPrice, Limit: 2}, []string{"cheap", "mid"}},
		{"page across the boundary", ChargerListQuery{Sort: ChargerListColPrice, Limit: 2, Offset: 2}, []string{"dear", "none"}},
		{"name", ChargerListQuery{Sort: ChargerListColName}, []string{"cheap", "dear", "mid", "none"}},
		{"id", ChargerListQuery{}, []string{"cheap", "none", "dear", "mid"}},
		{"search city", ChargerListQuery{Q: "gEnT"}, []string{"cheap", "none"}},
		{"search source name", ChargerListQuery{Q: "sunny"}, []string{"cheap", "none", "dear", "mid"}},
		{"search takes % and _ literally", ChargerListQuery{Q: "0%_t"}, []string{"dear"}},
		{"search does not span fields", ChargerListQuery{Q: "cheapGent"}, []string{}},
		{"has price", ChargerListQuery{HasPrice: true}, []string{"cheap", "dear", "mid"}},
		{"country", ChargerListQuery{Country: "nl"}, []string{}},
	} {
		if got := list(c.q); !equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
		c.q.Source = cpo
		if c.q.Limit == 0 {
			if n, err := s.ChargerListTotal(ctx, c.q); err != nil || n != len(c.want) {
				t.Errorf("%s: total %d (%v), want %d", c.what, n, err, len(c.want))
			}
		}
	}
	for _, col := range []ChargerListColumn{ChargerListColID, ChargerListColCity, ChargerListColPower, ChargerListColPlug, ChargerListColCurrent, ChargerListColAvailable, ChargerListColSource, ChargerListColUpdated} {
		if got := list(ChargerListQuery{Sort: col, Desc: true}); len(got) != 4 {
			t.Errorf("sort %s: %d rows, want 4", col, len(got))
		}
	}
}

// A retired charger isn't shown, so it can't stand in for a register entry.
func TestRetiredChargerSupersedesNothing(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, typ := range map[string]string{"sup-rich": "ocpi", "sup-reg": "bnetza"} {
		if err := s.SeedCPO(ctx, CPO{ID: id, Name: id, OCPIBaseURL: "https://example.invalid", SourceType: typ}); err != nil {
			t.Fatal(err)
		}
		resetCPO(t, s, id)
		if _, err := s.UpsertCharger(ctx, model.Connector{CPOID: id, EVSEUID: id, ConnectorID: "1", Lat: 48.5, Lon: 9.5, PlugType: "IEC_62196_T2"}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		if _, err := s.RecomputeSuperseded(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := s.CheapestNearby(ctx, NearbyQuery{Lat: 48.5, Lon: 9.5, RadiusM: 100, StaleAfter: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		shown := false
		for _, r := range rows {
			shown = shown || r.CPOID == "sup-reg"
		}
		var flag bool
		if err := s.Pool.QueryRow(ctx, `SELECT superseded FROM charger WHERE cpo_id='sup-reg'`).Scan(&flag); err != nil {
			t.Fatal(err)
		}
		if shown != want || flag == want {
			t.Errorf("register charger shown=%v superseded=%v, want shown=%v", shown, flag, want)
		}
	}
	check(false)
	if _, err := s.Pool.Exec(ctx, `UPDATE charger SET retired=true WHERE cpo_id='sup-rich'`); err != nil {
		t.Fatal(err)
	}
	check(true)
}

// The grid that preselects neighbours must not lose or add any: compare with the
// distance rule itself around cell borders, at several latitudes.
func TestRecomputeSuperseded_MatchesDistanceRule(t *testing.T) {
	ctx := t.Context()
	s, err := New(ctx, testdb.DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for id, typ := range map[string]string{"grid-rich": "ocpi", "grid-reg": "irve"} {
		if err := s.SeedCPO(ctx, CPO{ID: id, Name: id, OCPIBaseURL: "https://example.invalid", SourceType: typ}); err != nil {
			t.Fatal(err)
		}
		resetCPO(t, s, id)
		defer resetCPO(t, s, id)
	}
	if _, err := s.Pool.Exec(ctx, `
		INSERT INTO charger (cpo_id, evse_uid, connector_id, geom, plug_type)
		SELECT src, src||n||'/'||lat, '1',
		       ST_SetSRID(ST_MakePoint(-0.003 + 0.006*((n*k*7919) % 1000)/1000.0, lat + 0.003*((n*k*104729) % 997)/997.0), 4326)::geography,
		       CASE WHEN n % 3 = 0 THEN 'CHADEMO' ELSE 'IEC_62196_T2' END
		  FROM (VALUES ('grid-rich', 1), ('grid-reg', 13)) v(src, k), generate_series(1, 60) n, unnest(ARRAY[0.0, 36.0, 51.0, 71.9]) lat`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecomputeSuperseded(ctx); err != nil {
		t.Fatal(err)
	}
	var flagged, wrong int
	if err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE r.superseded), count(*) FILTER (WHERE r.superseded <> EXISTS (
			SELECT 1 FROM charger d WHERE d.cpo_id='grid-rich' AND d.plug_type = r.plug_type AND ST_DWithin(d.geom, r.geom, 40)))
		  FROM charger r WHERE r.cpo_id='grid-reg'`).Scan(&flagged, &wrong); err != nil {
		t.Fatal(err)
	}
	if wrong != 0 || flagged == 0 || flagged == 240 {
		t.Errorf("%d of 240 flagged, %d wrong", flagged, wrong)
	}
}
