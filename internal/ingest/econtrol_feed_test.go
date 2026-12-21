package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/appmire/charging/internal/econtrol"
)

const ecSearchBody = `[{"countryId":"AT","operatorId":"EPI","stationId":"S1","stationStatus":"ACTIVE","label":"x",
 "location":{"lat":47.0,"lon":15.4},"distance":1.0,
 "points":[{"evseId":"AT*006*E01","status":"AVAILABLE","capacityKw":22,"connectorType":[{"key":"CTYPE2"}],"electricityType":["AC_3_PHASE"],"location":{"lat":47.0,"lon":15.4}},
           {"evseId":"AT*006*E02","status":"AVAILABLE","capacityKw":22,"connectorType":[{"key":"CTYPE2"}],"electricityType":["AC_3_PHASE"],"location":{"lat":47.0,"lon":15.4}}]}]`

const ecDatexBody = `<?xml version="1.0" encoding="UTF-8"?>
<d2p:payload xmlns:d2p="http://datex2.eu/schema/3/d2Payload" xmlns:egi="http://datex2.eu/schema/3/energyInfrastructure" xmlns:ns3="http://datex2.eu/schema/3/facilities">
 <egi:energyInfrastructureSiteStatus><ns3:reference id="AT-006-EPI001"/>
  <egi:energyInfrastructureStationStatus><ns3:reference id="AT-006-EPI001-AT*006*E01"/>
   <egi:refillPointStatus><ns3:reference id="AT-006-EPI001-AT*006*E01-rp"/><egi:status>charging</egi:status></egi:refillPointStatus>
  </egi:energyInfrastructureStationStatus>
 </egi:energyInfrastructureSiteStatus>
</d2p:payload>`

func TestEcontrolAvailability_DatexOverlayAndFallback(t *testing.T) {
	var searches int64
	var datexDown atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search":
			atomic.AddInt64(&searches, 1)
			_, _ = w.Write([]byte(ecSearchBody))
		case "/datex2/v3.5/energy-infrastructure-status-publication":
			if datexDown.Load() {
				http.Error(w, "down", http.StatusBadGateway)
				return
			}
			_, _ = w.Write([]byte(ecDatexBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	f := econtrolFeed{cpoID: "at-econtrol", country: "AT", client: econtrol.New(srv.URL, "k")}
	status := func() map[string]string {
		t.Helper()
		conns, err := f.Availability(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, c := range conns {
			out[c.EVSEUID] = c.EVSEStatus
		}
		return out
	}

	// DATEX status wins; a point it does not list keeps the search status.
	if got := status(); got["AT*006*E01"] != "CHARGING" || got["AT*006*E02"] != "AVAILABLE" {
		t.Fatalf("overlay: %v", got)
	}
	n := atomic.LoadInt64(&searches)
	// The next pass reuses the searched points: one DATEX request, no searches.
	if got := status(); got["AT*006*E01"] != "CHARGING" || atomic.LoadInt64(&searches) != n {
		t.Fatalf("second pass searched again or lost the overlay: %v", got)
	}
	// DATEX down with only cached points: fresh statuses come from search.
	datexDown.Store(true)
	if got := status(); got["AT*006*E01"] != "AVAILABLE" || atomic.LoadInt64(&searches) == n {
		t.Fatalf("fallback: %v", got)
	}
}
