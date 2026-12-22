package ingest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/appmire/charging/internal/econtrol"
)

// A static-file source runs no price pass on a failing tariffs file, but one
// without such a file still delivers its locations.
func TestFileFeeds_TariffFileFailure(t *testing.T) {
	code := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "tariffs") {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`[{"id":"T1","currency":"EUR","elements":[{"price_components":[{"type":"ENERGY","price":0.5}]}]}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"L","coordinates":{"latitude":"51","longitude":"4"},"evses":[{"uid":"E","connectors":[{"id":"1","tariff_ids":["T1"]}]}]}]`))
	}))
	defer srv.Close()
	for name, f := range map[string]feed{
		"file": fileFeed{cpoID: "x", base: srv.URL},
		"gz":   gzFileFeed{cpoID: "x", locURL: srv.URL + "/locations.json.gz"},
	} {
		for _, c := range []struct{ code, conns, tariffs int }{{200, 1, 1}, {404, 1, 0}, {503, 0, 0}} {
			code = c.code
			conns, tariffs, err := f.Full(context.Background())
			if len(conns) != c.conns || len(tariffs) != c.tariffs || (err != nil) != (c.conns == 0) {
				t.Errorf("%s, tariffs http %d: %d connectors, %d tariffs, err = %v", name, c.code, len(conns), len(tariffs), err)
			}
		}
		code = 503
		if conns, err := f.Availability(context.Background()); err != nil || len(conns) != 1 {
			t.Errorf("%s availability: %d connectors, err = %v", name, len(conns), err)
		}
	}
}

func TestDatexFeed_ErrorHidesToken(t *testing.T) {
	f := datexFeed{cpoID: "x", url: datexURL("http://127.0.0.1:1/locations", "SECRET")}
	if _, _, err := f.Full(context.Background()); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

// A crawl in which one station keeps failing returns its data as a partial
// snapshot; an availability pass just uses the data.
func TestEControlFeed_PartialSnapshot(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/operators"):
			_, _ = w.Write([]byte(`[{"operatorId":"o"}]`))
		case strings.HasSuffix(r.URL.Path, "/stations"):
			var sts []string
			for i := 0; i < 40; i++ {
				sts = append(sts, fmt.Sprintf(`{"stationId":"s%d","latitude":47,"longitude":8}`, i))
			}
			_, _ = w.Write([]byte("[" + strings.Join(sts, ",") + "]"))
		case strings.Contains(r.URL.Path, "/s7/"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = fmt.Fprintf(w, `[{"evseId":%q}]`, r.URL.Path)
		}
	}))
	defer srv.Close()
	f := econtrolFeed{cpoID: "li-partial", country: "LI", client: econtrol.New(srv.URL, "k")}
	conns, _, err := f.Full(context.Background())
	if !errors.Is(err, errPartialSnapshot) || len(conns) != 39 {
		t.Errorf("Full: %d connectors, err = %v; want 39 with errPartialSnapshot", len(conns), err)
	}
	if conns, err := f.Availability(context.Background()); err != nil || len(conns) != 39 {
		t.Errorf("Availability: %d connectors, err = %v; want 39", len(conns), err)
	}
}
