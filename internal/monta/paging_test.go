package monta

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The server may serve fewer sites per page than asked for.
func TestLocations_ServerCapsPageSize(t *testing.T) {
	const served, total = 500, 1200
	c := New("a", "b")
	c.token, c.exp = "x", time.Now().Add(time.Hour)
	c.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		var page int
		_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
		var sites []string
		for i := (page - 1) * served; i < min(page*served, total); i++ {
			sites = append(sites, fmt.Sprintf(`{"energyInfrastructureStation":[{"refillPoint":[{"externalIdentifier":[{"identifier":"BE*MON*%d"}],"connector":[{}]}]}]}`, i))
		}
		body := fmt.Sprintf(`{"energyInfrastructureTable":[{"energyInfrastructureSite":[%s]}],"meta":{"page":%d,"perPage":%d,"total":%d}}`,
			strings.Join(sites, ","), page, served, total)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	conns, err := c.Locations(context.Background(), "monta", "BE")
	if err != nil || len(conns) != total {
		t.Fatalf("got %d connectors, err = %v; want %d", len(conns), err, total)
	}
}
