package econtrol

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A request that fails once is retried; a station that is gone (404) is empty.
// Neither makes the crawl partial.
func TestPoints_RetriesAndGoneStations(t *testing.T) {
	fastRetries(t)
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		n := hits[r.URL.Path]
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/gone/"):
			http.NotFound(w, r)
		case n < crawlAttempts:
			w.WriteHeader(http.StatusBadGateway)
		default:
			fmt.Fprintf(w, `[{"evseId":%q}]`, r.URL.Path)
		}
	}))
	defer srv.Close()
	var sts []Station
	for _, id := range []string{"a", "b", "gone"} {
		sts = append(sts, Station{OperatorID: "o", Station: stationJSON{StationID: id, Latitude: 48, Longitude: 16}})
	}
	conns, _, err := New(srv.URL, "k").Points(context.Background(), "at", "AT", sts)
	if err != nil || len(conns) != 2 {
		t.Fatalf("got %d connectors, err = %v; want 2 and no error", len(conns), err)
	}
}
