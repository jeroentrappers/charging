package ocpi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func serve(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// An empty page before the advertised total is a lost page, not the end.
func TestClient_EmptyPageBeforeTotalIsAnError(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "300")
		if r.URL.Query().Get("offset") == "200" {
			fmt.Fprint(w, `{"status_code":1000,"data":null}`)
			return
		}
		fmt.Fprint(w, `{"status_code":1000,"data":[`+strings.TrimSuffix(strings.Repeat(`{"id":"x"},`, 100), ",")+`]}`)
	})
	locs, err := New(srv.URL, "").Locations(context.Background())
	if !errors.Is(err, io.ErrUnexpectedEOF) || locs != nil {
		t.Fatalf("got %d locations, err = %v; want no data and an ErrUnexpectedEOF", len(locs), err)
	}
}

func TestUnmarshal_ZonelessTimestamps(t *testing.T) {
	env, err := Unmarshal[Envelope[Location]]([]byte(`{"timestamp":"2015-06-29T20:39:09","data":[
		{"id":"1","last_updated":"2015-06-29T20:39:09","evses":[{"uid":"E","last_updated":"","connectors":[{"id":"1","last_updated":"2015-06-29T20:39:09.5"}]}]},
		{"id":"2","last_updated":"2015-06-29T20:39:09+02:00"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2015, 6, 29, 20, 39, 9, 0, time.UTC)
	if len(env.Data) != 2 || !env.Data[0].LastUpdated.Equal(want) || !env.Data[1].LastUpdated.Equal(want.Add(-2*time.Hour)) {
		t.Errorf("got %+v", env.Data)
	}
	if _, err := Unmarshal[Location]([]byte(`{"id":5}`)); err == nil {
		t.Error("other type errors must still be reported")
	}
}

func TestFetchArray_Shapes(t *testing.T) {
	gz := func(s string) string {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write([]byte(s))
		_ = zw.Close()
		return b.String()
	}
	cases := []struct {
		name, body string
		want       int // -1: error
	}{
		{"bare array", `[{"id":"a"},{"id":"b"}]`, 2},
		{"empty array", ` [] `, 0},
		{"envelope", `{"status_code":1000,"meta":{"x":[1]},"data":[{"id":"a"}],"timestamp":"2026-01-01T00:00:00Z"}`, 1},
		{"envelope with null data", `{"data":null}`, 0},
		{"gzip", gz(`[{"id":"a"}]`), 1},
		{"truncated between records", `[{"id":"a"}`, -1},
		{"truncated after a comma", `[{"id":"a"},`, -1},
		{"truncated envelope", `{"data":[{"id":"a"}]`, -1},
		{"truncated gzip", gz(`[{"id":"a"},{"id":"b"}]`)[:20], -1},
		{"empty body", ``, -1},
		{"trailing data", `[{"id":"a"}]]`, -1},
		{"html", `<html>`, -1},
		{"data is an object", `{"data":{"id":"a"}}`, -1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := serve(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, c.body) })
			got, err := FetchArray[Location](context.Background(), srv.URL, "")
			if (err != nil) != (c.want < 0) || (err == nil && len(got) != c.want) {
				t.Errorf("got %d records, err = %v; want %d", len(got), err, c.want)
			}
		})
	}
}

func TestFetchArray_StatusError(t *testing.T) {
	srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "gone fishing", http.StatusServiceUnavailable)
	})
	_, err := FetchArray[Location](context.Background(), srv.URL, "")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 503 || err.Error() != "http 503: gone fishing" {
		t.Errorf("err = %v", err)
	}
}

type memSink struct {
	locs map[string]Location
	tars map[string]Tariff
}

func (m *memSink) PutLocation(_ context.Context, _ string, l Location) error {
	m.locs[l.ID] = l
	return nil
}
func (m *memSink) PutTariff(_ context.Context, _ string, t Tariff) error {
	m.tars[t.ID] = t
	return nil
}
func (m *memSink) DeleteLocation(context.Context, string, string) error { return nil }
func (m *memSink) DeleteTariff(context.Context, string, string) error   { return nil }
func (m *memSink) PushedLocation(_, id string) (Location, bool)         { l, ok := m.locs[id]; return l, ok }
func (m *memSink) PushedTariff(_, id string) (Tariff, bool)             { t, ok := m.tars[id]; return t, ok }

func TestServer_PartialUpdates(t *testing.T) {
	sink := &memSink{locs: map[string]Location{}, tars: map[string]Tariff{}}
	server := &Server{Authorize: func(string) (string, bool) { return "cpo", true }, Sink: sink, Log: slog.New(slog.DiscardHandler)}
	srv := httptest.NewServer(server.Routes())
	defer srv.Close()
	do := func(method, path, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+"/2.2.1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Token "+base64.StdEncoding.EncodeToString([]byte("x")))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	const L = "/locations/BE/CPO/L1"
	if got := do("PATCH", L+"/E1", `{"status":"CHARGING"}`); got != http.StatusNotFound || len(sink.locs) != 0 {
		t.Fatalf("patch of an unknown location: %d, stored %v", got, sink.locs)
	}
	do("PUT", L, `{"id":"L1","name":"Site","evses":[{"uid":"E1","status":"AVAILABLE","connectors":[{"id":"1","standard":"IEC_62196_T2","tariff_ids":["T1"]}]},{"uid":"E2","status":"AVAILABLE"}]}`)
	before := sink.locs["L1"]
	for _, step := range []struct{ method, path, body string }{
		{"PATCH", L + "/E1", `{"status":"CHARGING","last_updated":"2026-01-01T00:00:00"}`},
		{"PATCH", L + "/E1/1", `{"max_electric_power":22000}`},
		{"PATCH", L, `{"name":"New name"}`},
		{"PUT", L + "/E3", `{"uid":"E3","status":"OUTOFORDER"}`},
	} {
		if got := do(step.method, step.path, step.body); got != 200 {
			t.Fatalf("%s %s: http %d", step.method, step.path, got)
		}
	}
	l := sink.locs["L1"]
	if l.Name != "New name" || len(l.EVSEs) != 3 || l.EVSEs[0].Status != "CHARGING" || l.EVSEs[2].Status != "OUTOFORDER" {
		t.Fatalf("location = %+v", l)
	}
	if c := l.EVSEs[0].Connectors; len(c) != 1 || c[0].Standard != "IEC_62196_T2" || c[0].MaxElectricPower != 22000 || c[0].Tariff() != "T1" {
		t.Errorf("connector = %+v", c)
	}
	if before.EVSEs[0].Status != "AVAILABLE" || before.EVSEs[0].Connectors[0].MaxElectricPower != 0 {
		t.Error("a patch modified the stored object in place")
	}

	do("PUT", "/tariffs/BE/CPO/T1", `{"id":"T1","currency":"EUR","elements":[{"price_components":[{"type":"ENERGY","price":0.5}]}]}`)
	do("PATCH", "/tariffs/BE/CPO/T1", `{"currency":"CHF"}`)
	if tar := sink.tars["T1"]; tar.Currency != "CHF" || len(tar.Elements) != 1 {
		t.Errorf("tariff = %+v", tar)
	}
	if got := do("PUT", L, `{"id":"`+strings.Repeat("x", maxPushBytes)+`"}`); got != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: http %d", got)
	}
}
